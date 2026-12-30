package database

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// ftsTestPoems 写入两首诗，第一首有两段，供跨段匹配使用。
func ftsTestPoems(t *testing.T, repo *Repository) {
	t.Helper()
	require.NoError(t, repo.InsertPoem(&Poem{
		ID: 1, Title: "静夜思", Content: datatypes.JSON(`["床前明月光，疑是地上霜。","举头望明月，低头思故乡。"]`),
	}))
	require.NoError(t, repo.InsertPoem(&Poem{
		ID: 2, Title: "春晓", Content: datatypes.JSON(`["春眠不觉晓，处处闻啼鸟。"]`),
	}))
}

// indexedDocs 返回索引里含有 trigram 词条 term 的行数，直接读索引而不经 LIKE 的原文复核。
func indexedDocs(t *testing.T, db *DB, lang Lang, term string) int64 {
	t.Helper()
	vocab := "vocab_" + langSuffix(lang)
	require.NoError(t, db.Exec("CREATE VIRTUAL TABLE IF NOT EXISTS "+vocab+" USING fts5vocab("+PoemsFtsTable(lang)+", 'row')").Error)
	var docs int64
	require.NoError(t, db.Raw("SELECT COALESCE(SUM(doc), 0) FROM "+vocab+" WHERE term = ?", term).Scan(&docs).Error)
	return docs
}

// checkFtsFollowsPoems 改标题、改正文、改无关的列、删除，每一步之后索引都要与 poems 表一致。
func checkFtsFollowsPoems(t *testing.T, db *DB) {
	t.Helper()
	repo := NewRepository(db)
	table := PoemsTable(LangHans)
	matches := func(column, query string) []int64 {
		ids, err := repo.ftsColumnMatches(column, query)
		require.NoError(t, err)
		return ids
	}

	assert.Equal(t, []int64{1}, matches("title", "静夜思"))
	assert.Equal(t, []int64{1}, matches("content_text", "地上霜。举头望"), "paragraphs are joined without a separator")
	assert.Equal(t, int64(1), indexedDocs(t, db, LangHans, "床前明"))

	require.NoError(t, db.Exec("UPDATE "+table+" SET content = ? WHERE id = 1", `["白日依山尽，黄河入海流。"]`).Error)
	assert.Empty(t, matches("content_text", "床前明月"))
	assert.Equal(t, []int64{1}, matches("content_text", "白日依山"))
	assert.Zero(t, indexedDocs(t, db, LangHans, "床前明"), "the old text must leave the index, not just fail the LIKE recheck")
	assert.Equal(t, int64(1), indexedDocs(t, db, LangHans, "白日依"))

	require.NoError(t, db.Exec("UPDATE "+table+" SET title = '登鹳雀楼' WHERE id = 1").Error)
	assert.Empty(t, matches("title", "静夜思"))
	assert.Equal(t, []int64{1}, matches("title", "登鹳雀"))
	assert.Zero(t, indexedDocs(t, db, LangHans, "静夜思"))

	require.NoError(t, db.Exec("UPDATE "+table+" SET anthology = 1 WHERE id = 1").Error)
	assert.Equal(t, []int64{1}, matches("content_text", "白日依山"))
	assert.Equal(t, int64(1), indexedDocs(t, db, LangHans, "白日依"))

	require.NoError(t, db.Exec("DELETE FROM "+table+" WHERE id = 1").Error)
	assert.Empty(t, matches("content_text", "白日依山"))
	assert.Zero(t, indexedDocs(t, db, LangHans, "白日依"))
	assert.Equal(t, []int64{2}, matches("content_text", "春眠不觉"))
}

func shadowTables(t *testing.T, db *DB, lang Lang) []string {
	t.Helper()
	var names []string
	require.NoError(t, db.Raw("SELECT name FROM sqlite_master WHERE type = 'table' AND name GLOB ?", PoemsFtsTable(lang)+"_*").
		Scan(&names).Error)
	return names
}

func TestFtsKeepsNoCopyOfTheText(t *testing.T) {
	db := setupFullTestDB(t)
	ftsTestPoems(t, NewRepository(db))

	external, err := db.ftsIsExternalContent(PoemsFtsTable(LangHans))
	require.NoError(t, err)
	assert.True(t, external)

	shadows := shadowTables(t, db, LangHans)
	assert.Contains(t, shadows, PoemsFtsTable(LangHans)+"_data")
	assert.NotContains(t, shadows, PoemsFtsTable(LangHans)+"_content")
	assert.NotContains(t, shadows, PoemsFtsTable(LangHans)+"_docsize")

	checkFtsFollowsPoems(t, db)
}

// selfContainedFts 把库改回早先的样子：FTS 表自己存一份文本，没有读回原文的视图。
// withTriggers 为 false 时不建同步触发器。
func selfContainedFts(t *testing.T, db *DB, withTriggers bool) {
	t.Helper()
	poemTable, ftsTable := PoemsTable(LangHans), PoemsFtsTable(LangHans)
	for _, suffix := range []string{"ai", "ad", "au"} {
		require.NoError(t, db.Exec("DROP TRIGGER "+poemTable+"_fts_"+suffix).Error)
	}
	require.NoError(t, db.Exec("DROP TABLE "+ftsTable).Error)
	require.NoError(t, db.Exec("DROP VIEW "+poemsFtsSourceView(LangHans)).Error)
	require.NoError(t, db.Exec("CREATE VIRTUAL TABLE "+ftsTable+" USING fts5(title, content_text, tokenize='trigram')").Error)
	if withTriggers {
		for _, trigger := range ftsSyncTriggers(poemTable, ftsTable, false) {
			require.NoError(t, db.Exec(trigger).Error)
		}
	}
}

func TestMigrateKeepsSelfContainedFts(t *testing.T) {
	for _, withTriggers := range []bool{true, false} {
		db := setupFullTestDB(t)
		selfContainedFts(t, db, withTriggers)

		require.NoError(t, db.Migrate())

		external, err := db.ftsIsExternalContent(PoemsFtsTable(LangHans))
		require.NoError(t, err)
		assert.False(t, external, "an existing index is served as it is")
		assert.Contains(t, shadowTables(t, db, LangHans), PoemsFtsTable(LangHans)+"_content")

		// 触发器缺了也要按这张表的形态补，而不是按新表的
		ftsTestPoems(t, NewRepository(db))
		checkFtsFollowsPoems(t, db)
	}
}

func TestMigrateRecreatesDroppedFts(t *testing.T) {
	db := setupFullTestDB(t)
	selfContainedFts(t, db, true)
	ftsTestPoems(t, NewRepository(db))
	// 表没了，为它写的触发器还在
	require.NoError(t, db.Exec("DROP TABLE "+PoemsFtsTable(LangHans)).Error)

	require.NoError(t, db.Migrate())

	external, err := db.ftsIsExternalContent(PoemsFtsTable(LangHans))
	require.NoError(t, err)
	assert.True(t, external)
	// 已有的诗回填进了新索引，之后的写入由换过的触发器同步
	checkFtsFollowsPoems(t, db)
}
