#!/bin/sh
set -e

# Configuration
DATA_DIR="data"
DB_FILE="poetry.db"
DB_PATH="${DATA_DIR}/${DB_FILE}"
CHECKSUM_FILE="${DATA_DIR}/checksums.txt"
RELEASES_URL="https://github.com/palemoky/chinese-poetry-api/releases"

# Print the minor version (X.Y) of release version $1, or nothing if $1 is not
# a release version (a branch build such as "main", or unset).
minor_version() {
    printf '%s\n' "${1#v}" | sed -n 's/^\([0-9][0-9]*\.[0-9][0-9]*\)\.[0-9][0-9]*\([-+].*\)\{0,1\}$/\1/p'
}

# Decide which release to download the data from and set GITHUB_RELEASE_URL.
#
# Data is only published with x.y.0 releases, so an image uses the data of its
# own minor version (image 0.9.3 -> release v0.9.0) rather than the latest one:
# a later release may lay the database out in a way this image has never been
# tested with. APP_VERSION is set when the image is built.
#
# The latest release is used instead when the image has no release version, and
# when its own release has no data: the image of an x.y.0 release is published
# several minutes before its data, and pre-releases publish none. The next
# start moves on to the matching data once it is there.
#
# Override DATA_RELEASE_URL to download from a mirror.
resolve_release_url() {
    if [ -n "${DATA_RELEASE_URL}" ]; then
        GITHUB_RELEASE_URL="${DATA_RELEASE_URL}"
        return
    fi

    GITHUB_RELEASE_URL="${RELEASES_URL}/latest/download"
    minor=$(minor_version "${APP_VERSION}")
    if [ -z "$minor" ]; then
        return
    fi

    pinned="${RELEASES_URL}/download/v${minor}.0"
    # Only a definite 404 means "no data in that release". On a network error
    # stay with the pinned release, so an offline start can never replace the
    # database with one from a different release.
    status=$(curl -sL -o /dev/null -w '%{http_code}' "${pinned}/checksums.txt" || true)
    if [ "$status" = "404" ]; then
        echo "No data published for v${minor}.0 yet, using the latest release"
        return
    fi
    GITHUB_RELEASE_URL="${pinned}"
}

# Drop root privileges. In the Docker image the container starts as root so the
# data volume can be handed over to the unprivileged user first: volumes created
# by older images are root-owned, and the server needs write access there even
# with a read-only database (SQLite creates the -shm file next to a WAL database).
RUN_AS="poetry"
if [ "$(id -u)" = "0" ] && id "$RUN_AS" >/dev/null 2>&1 && command -v su-exec >/dev/null 2>&1; then
    mkdir -p "${DATA_DIR}"
    chown -R "$RUN_AS:$RUN_AS" "${DATA_DIR}"
    exec su-exec "$RUN_AS" "$0" "$@"
fi

echo "=== Chinese Poetry API Startup ==="

# Create data directory if it doesn't exist
mkdir -p "${DATA_DIR}"

resolve_release_url
echo "Data source: ${GITHUB_RELEASE_URL}"

# Print the checksum recorded for file $1 in checksums file $2 (empty if absent).
checksum_of() {
    awk -v f="$1" '$2 == f || $2 == "*" f { print $1 }' "$2"
}

# Download, verify and install the database.
# Everything goes to temporary files first and only replaces the local copy once
# verified, so a failed download never leaves a broken or half-updated data dir.
# Returns non-zero on failure instead of exiting, letting the caller fall back
# to an existing local database.
download_database() {
    echo "Downloading checksums..."

    tmp_checksum="${CHECKSUM_FILE}.tmp"
    if ! curl -Lfo "${tmp_checksum}" "${GITHUB_RELEASE_URL}/checksums.txt"; then
        echo "ERROR: Failed to download checksums"
        rm -f "${tmp_checksum}"
        return 1
    fi

    # Prefer the zstd archive (about 16% smaller, much faster to unpack). Older
    # releases only have the gzip one, and images without zstd fall back to it too.
    archive="${DB_FILE}.gz"
    if command -v zstd >/dev/null 2>&1 && checksum_of "${DB_FILE}.zst" "${tmp_checksum}" | grep -q .; then
        archive="${DB_FILE}.zst"
    fi
    tmp_archive="${DATA_DIR}/${archive}.tmp"

    echo "Downloading ${archive}..."
    if ! curl -Lfo "${tmp_archive}" "${GITHUB_RELEASE_URL}/${archive}"; then
        echo "ERROR: Failed to download database"
        rm -f "${tmp_archive}" "${tmp_checksum}"
        return 1
    fi

    # Verify downloaded archive
    echo "Verifying download integrity..."
    expected_checksum=$(checksum_of "${archive}" "${tmp_checksum}")

    if [ -z "$expected_checksum" ]; then
        echo "ERROR: Could not find checksum for ${archive}"
        rm -f "${tmp_archive}" "${tmp_checksum}"
        return 1
    fi

    actual_checksum=$(sha256sum "${tmp_archive}" | awk '{print $1}')

    if [ "$actual_checksum" != "$expected_checksum" ]; then
        echo "ERROR: Checksum mismatch!"
        echo "  Expected: $expected_checksum"
        echo "  Actual:   $actual_checksum"
        rm -f "${tmp_archive}" "${tmp_checksum}"
        return 1
    fi

    echo "✓ Download verified"

    # Extract next to the target, then swap it in with a rename.
    # The zstd archive is built with --long=27, which decompression must match.
    echo "Extracting ${DB_FILE}..."
    case "${archive}" in
        *.zst) extract="zstd -d --long=27 -q -c" ;;
        *)     extract="gunzip -c" ;;
    esac
    if ! ${extract} "${tmp_archive}" > "${DB_PATH}.tmp"; then
        echo "ERROR: Failed to extract database"
        rm -f "${tmp_archive}" "${tmp_checksum}" "${DB_PATH}.tmp"
        return 1
    fi

    # The server opens the database in WAL mode. If it was killed rather than
    # stopped cleanly, the old database's -wal/-shm files are still here, and
    # SQLite would replay that WAL onto the new file and corrupt it.
    rm -f "${DB_PATH}-wal" "${DB_PATH}-shm"
    mv -f "${DB_PATH}.tmp" "${DB_PATH}"
    mv -f "${tmp_checksum}" "${CHECKSUM_FILE}"
    rm -f "${tmp_archive}"

    echo "✓ Database ready: $DB_PATH"
}

# Check whether a newer database has been released.
# Returns 0 when up to date, 1 when an update is available, and 2 when the
# check itself failed (e.g. no network) - the latter must not be mistaken for
# "update available", or an offline restart would fail on the download.
check_for_updates() {
    echo "Checking for updates..."

    temp_checksum=$(mktemp)
    if ! curl -Lfo "$temp_checksum" "${GITHUB_RELEASE_URL}/checksums.txt"; then
        echo "Warning: Could not fetch latest checksums, skipping update check"
        rm -f "$temp_checksum"
        return 2
    fi

    if cmp -s "$temp_checksum" "$CHECKSUM_FILE"; then
        echo "✓ Database is up to date"
        rm -f "$temp_checksum"
        return 0
    fi

    echo "→ New database version available"
    remote_checksum=$(checksum_of "${DB_FILE}.gz" "$temp_checksum")
    local_checksum=$(checksum_of "${DB_FILE}.gz" "$CHECKSUM_FILE")
    echo "  Local:  $(echo "$local_checksum" | cut -c1-16)..."
    echo "  Remote: $(echo "$remote_checksum" | cut -c1-16)..."

    rm -f "$temp_checksum"
    return 1
}

# Main logic
if [ -f "$DB_PATH" ] && [ -f "$CHECKSUM_FILE" ]; then
    echo "Database found: $DB_PATH"

    status=0
    check_for_updates || status=$?

    case "$status" in
        1)
            echo "Updating database..."
            if ! download_database; then
                echo "Warning: Update failed, keeping the existing database"
            fi
            ;;
        2)
            echo "Using the existing database"
            ;;
    esac
elif [ -f "$DB_PATH" ]; then
    # A database without checksums can't be checked for updates; try to
    # refresh it, but a working local copy is still better than not starting.
    echo "Database found without checksums, downloading..."
    if ! download_database; then
        echo "Warning: Download failed, using the existing database"
    fi
else
    echo "Database not found, downloading..."
    download_database || exit 1
fi

# Semantic search (optional) needs the vector file released with the database.
# It is about 200MB, so only fetch it when an embedding API is configured.
VECTORS_PATH="${VECTORS_PATH:-${DATA_DIR}/poetry-vectors.db}"
VECTORS_ARCHIVE="poetry-vectors.db.zst"
VECTORS_CHECKSUM_FILE="${VECTORS_PATH}.sha256"

# Download the vector file matching the installed database. Failures only
# disable semantic search; the server still starts.
download_vectors() {
    expected=$(checksum_of "${VECTORS_ARCHIVE}" "${CHECKSUM_FILE}")
    if [ -z "$expected" ]; then
        echo "No vector file in this release; semantic search stays off"
        return 0
    fi
    if [ -f "$VECTORS_PATH" ] && [ "$(cat "$VECTORS_CHECKSUM_FILE" 2>/dev/null)" = "$expected" ]; then
        echo "✓ Vector file is up to date"
        return 0
    fi
    if ! command -v zstd >/dev/null 2>&1; then
        echo "Warning: zstd is not installed, cannot unpack the vector file"
        return 1
    fi

    tmp_archive="${VECTORS_PATH}.zst.tmp"
    echo "Downloading ${VECTORS_ARCHIVE}..."
    if ! curl -Lfo "${tmp_archive}" "${GITHUB_RELEASE_URL}/${VECTORS_ARCHIVE}"; then
        echo "Warning: Failed to download the vector file"
        rm -f "${tmp_archive}"
        return 1
    fi
    actual=$(sha256sum "${tmp_archive}" | awk '{print $1}')
    if [ "$actual" != "$expected" ]; then
        echo "Warning: Vector file checksum mismatch"
        rm -f "${tmp_archive}"
        return 1
    fi
    if ! zstd -d --long=27 -q -c "${tmp_archive}" > "${VECTORS_PATH}.tmp"; then
        echo "Warning: Failed to extract the vector file"
        rm -f "${tmp_archive}" "${VECTORS_PATH}.tmp"
        return 1
    fi
    mv -f "${VECTORS_PATH}.tmp" "${VECTORS_PATH}"
    echo "$expected" > "${VECTORS_CHECKSUM_FILE}"
    rm -f "${tmp_archive}"
    echo "✓ Vector file ready: ${VECTORS_PATH}"
}

# The checksums file is only replaced after a verified database install, so the
# vector file it points to always belongs to the database in place.
if [ -n "${EMBEDDING_API_URL}" ] && [ -f "$CHECKSUM_FILE" ]; then
    download_vectors || echo "Semantic search will stay off until the vector file is available"
fi

echo "Starting API server..."
exec ./server
