package database

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/palemoky/chinese-poetry-api/internal/classifier"
)

// DB 是对 gorm.DB 连接的封装。
type DB struct {
	*gorm.DB

	// counts 缓存分页查询的 COUNT 结果。放在 DB 而不是 Repository 上，
	// 是因为 Repository.WithLang 每次都会返回一个新实例（每个请求至少一次），
	// 挂在 Repository 上的缓存永远不会被命中。
	counts countCache

	// idLists 缓存短查询经倒排索引求出的完整命中列表，理由同上。
	idLists idListCache

	// anthologies 缓存收在选本里的诗词 id，理由同上。
	anthologies anthologyCache
}

// Open 以读写方式打开 SQLite 数据库连接，供数据导入使用。
// maxOpenConns：最大连接数，传 0 则取保守默认值 1。
// maxIdleConns：最大空闲连接数，传 0 则取默认值 1。
func Open(path string, maxOpenConns, maxIdleConns int) (*DB, error) {
	// 针对写入优化的 SQLite 连接串：
	// _journal_mode=WAL   使用 WAL 日志以提升并发能力
	// _synchronous=NORMAL 在安全性与性能之间取平衡
	return open(path+"?_foreign_keys=on&_journal_mode=WAL&_synchronous=NORMAL&"+commonDSNParams, maxOpenConns, maxIdleConns)
}

// OpenReadOnly 以只读方式打开数据库，供 API 服务使用。
//
// 服务运行期间语料是只读的（数据由 processor 离线导入），只读打开让这一点由
// SQLite 来保证，而不是靠约定：任何误写都会直接报错，而不是悄悄改动线上数据。
// _query_only 在连接层面再拦一道，覆盖 mode=ro 管不到的 PRAGMA 等写操作。
//
// 发布的数据库是 WAL 模式，SQLite 只读打开 WAL 库时仍需创建 -shm 文件，
// 因此数据库所在目录必须可写（Docker 镜像中的 data 卷满足这一点）。
func OpenReadOnly(path string, maxOpenConns, maxIdleConns int) (*DB, error) {
	// mode=ro 只在 file: URI 形式的 DSN 中生效，普通路径后的 mode 参数会被静默忽略
	db, err := open("file:"+path+"?mode=ro&_query_only=1&"+commonDSNParams, maxOpenConns, maxIdleConns)
	if err != nil {
		return nil, err
	}

	// Ping 不会真正打开数据库文件。这里读一次 schema，让文件缺失、损坏或
	// 目录不可写（无法创建 -shm）在启动时就报错，而不是等到第一个请求。
	var tables int64
	if err := db.Raw("SELECT count(*) FROM sqlite_master").Scan(&tables).Error; err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to read database %s: %w", path, err)
	}
	return db, nil
}

// OpenForServing 打开供 API 服务使用的数据库：先补齐结构，再以只读方式提供服务。
//
// 服务端只读数据，但启动时仍要跑一次迁移：查询依赖的部分结构（如物化的
// authors.poem_count 与 counters 计数器）是随版本新增的，用户卷里的老库并不存在，
// 直接起服务只会在第一个请求上报 "no such column"。迁移需要写权限，
// 因此用一条临时的读写连接完成后即关闭，之后的所有请求都走只读连接。
// Migrate 是幂等的，只补缺失的表、列、索引与触发器，不会改动已导入的诗词。
//
// 读写模式下 SQLite 会为不存在的路径建一个空库，迁移随后还会把它补成一个
// 结构完整、却一首诗也没有的库，因此打开前先确认文件存在。
func OpenForServing(path string, maxOpenConns, maxIdleConns int) (*DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("database not found: %w", err)
	}

	rw, err := Open(path, 1, 1)
	if err != nil {
		return nil, err
	}
	migrateErr := rw.Migrate()
	if err := rw.Close(); err != nil && migrateErr == nil {
		migrateErr = fmt.Errorf("failed to close migration connection: %w", err)
	}
	if migrateErr != nil {
		return nil, fmt.Errorf("failed to migrate database: %w", migrateErr)
	}

	return OpenReadOnly(path, maxOpenConns, maxIdleConns)
}

// commonDSNParams 是读写与只读两种连接共用的参数：
// _busy_timeout=5000  数据库被锁时最多等待 5 秒
// _cache_size=-64000  每个连接 64MB 页缓存（负值单位为 KB，正值为页数）
// _temp_store=MEMORY  临时表与临时索引放在内存中
//
// 不用 cache=shared：SQLite 官方不建议使用共享缓存，它在多连接并发时会改用
// 表级锁，读请求之间可能互相返回 SQLITE_LOCKED，而 WAL 本身已能让读者互不阻塞。
const commonDSNParams = "_busy_timeout=5000&_cache_size=-64000&_temp_store=MEMORY"

func open(dsn string, maxOpenConns, maxIdleConns int) (*DB, error) {
	config := &gorm.Config{
		Logger:      logger.Default.LogMode(logger.Silent), // 调试时可改为 logger.Info
		NowFunc:     time.Now,
		PrepareStmt: true, // 预编译语句以提升性能
	}

	db, err := gorm.Open(sqlite.Open(dsn), config)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// 取出底层 sql.DB 以配置连接池
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get underlying sql.DB: %w", err)
	}

	// 默认只用 1 条连接，对数据导入这类写密集场景更安全；
	// 以读为主的 API 服务可以调大。
	if maxOpenConns <= 0 {
		maxOpenConns = 1
	}
	if maxIdleConns <= 0 {
		maxIdleConns = 1
	}

	sqlDB.SetMaxOpenConns(maxOpenConns)
	sqlDB.SetMaxIdleConns(maxIdleConns)
	sqlDB.SetConnMaxLifetime(5 * time.Minute)

	// 探活，确认连接可用
	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	return &DB{DB: db}, nil
}

// NewDBFromGorm 包装一个已有的 gorm.DB 连接，便于测试时注入自定义配置。
func NewDBFromGorm(db *gorm.DB) *DB {
	return &DB{DB: db}
}

// Migrate 为简体、繁体两套表创建全部表结构、索引与初始数据。
// metadataImportFinalized 标记数据库已由 FinalizeImport 收尾。
const metadataImportFinalized = "import_finalized"

// importFinalized 判断数据库是否已收尾。metadata 表不存在（如测试只建了部分表）时视为未收尾。
func (db *DB) importFinalized() bool {
	var n int64
	err := db.Raw("SELECT COUNT(*) FROM metadata WHERE key = ?", metadataImportFinalized).Scan(&n).Error
	return err == nil && n > 0
}

// FinalizeImport 删除只在导入时用到的结构，供导入全部完成、VACUUM 之前调用。
//
// 唯一索引 (title, content_hash, author_id) 与 content_hash 列只用于导入时跳过重复记录：
// 去重本来就在写库前完成，二者在发布库里只占空间（两套表合计约 100MB）。
// 删掉以后库里不能再导入数据，因此同时写入标记，让之后的 Migrate 不再重建它们。
// 另外合并 FTS 索引的分段：逐批写入会留下许多小分段，合并后更小，查询也少查几段。
//
// 诗词表的 created_at 清成 NULL：它记的是导入那一刻的时间，精确到纳秒，没有接口返回它，
// 却占诗词表一成多的空间，而且几乎压不动（发布包因此大约 20MB）。
// 列本身留着，空列不占地方：旧镜像启动时会自动下载最新的库，v0.6.1 及更早的代码里
// 还有按 created_at 排序的查询（虽然没有接口调用它），直接读库的人也可能引用这一列。
// 用删列再加列而不是 UPDATE：与上面删 content_hash 一样，ALTER 不经过 poems 表上的触发器。
func (db *DB) FinalizeImport() error {
	for _, lang := range []Lang{LangHans, LangHant} {
		poemTable := PoemsTable(lang)
		ftsTable := PoemsFtsTable(lang)
		for _, stmt := range []string{
			fmt.Sprintf("DROP INDEX IF EXISTS idx_%s_unique_author", poemTable),
			fmt.Sprintf("DROP INDEX IF EXISTS idx_%s_unique", poemTable),
			fmt.Sprintf("ALTER TABLE %s DROP COLUMN content_hash", poemTable),
			fmt.Sprintf("ALTER TABLE %s DROP COLUMN created_at", poemTable),
			fmt.Sprintf("ALTER TABLE %s ADD COLUMN created_at DATETIME", poemTable),
			fmt.Sprintf("INSERT INTO %s(%s) VALUES('optimize')", ftsTable, ftsTable),
		} {
			if err := db.Exec(stmt).Error; err != nil {
				return fmt.Errorf("failed to finalize %s: %s: %w", poemTable, stmt, err)
			}
		}
	}

	return db.Exec(
		`INSERT OR REPLACE INTO metadata (key, value, updated_at) VALUES (?, ?, ?)`,
		metadataImportFinalized, "1", time.Now(),
	).Error
}

func (db *DB) Migrate() error {
	// 先建元数据表
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS metadata (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`).Error; err != nil {
		return fmt.Errorf("failed to create metadata table: %w", err)
	}

	langs := []Lang{LangHans, LangHant}

	// 分步建表，每一步把简繁两套都建完再进入下一步，而不是一个语言变体从头建到尾。
	//
	// 这决定了各表在发布库文件里的先后：VACUUM 按建表顺序逐张表写出。两个变体的内容
	// 大半相同（多数字简繁同形，诗的 ID 也一一对应），但发布时 zstd 的长距离匹配只看得到
	// 128MB 以内的重复（--long=27）。逐个变体建表时，两张诗词表之间隔着一百多 MB 的 FTS 索引，
	// 互相够不着；按步骤建表后两张诗词表相邻、两份倒排索引相邻，能互相去重。
	// 37 万首的语料上发布包因此从 305MB 降到 258MB。
	for _, step := range db.migrationSteps() {
		for _, lang := range langs {
			if err := step(lang); err != nil {
				return fmt.Errorf("failed to migrate tables for %s: %w", lang, err)
			}
		}
	}

	// 写入各语言变体的初始数据
	for _, lang := range langs {
		if err := db.insertInitialDataForLang(lang); err != nil {
			return fmt.Errorf("failed to insert initial data for %s: %w", lang, err)
		}
	}

	// 更新 schema 版本号
	if err := db.Exec(
		`INSERT OR REPLACE INTO metadata (key, value, updated_at) VALUES (?, ?, ?)`,
		"schema_version",
		fmt.Sprintf("%d", SchemaVersion),
		time.Now(),
	).Error; err != nil {
		return fmt.Errorf("failed to update schema version: %w", err)
	}

	return nil
}

// migrationSteps 返回为一个语言变体建表的各个步骤，后一步依赖前一步：
// FTS 索引建在诗词表上，倒排索引又从 FTS 表构建。
func (db *DB) migrationSteps() []func(Lang) error {
	return []func(Lang) error{db.migrateBaseTablesForLang, db.migrateFtsForLang, db.migrateCharIndex}
}

// migrateTablesForLang 为指定语言变体创建全部表与索引。
func (db *DB) migrateTablesForLang(lang Lang) error {
	for _, step := range db.migrationSteps() {
		if err := step(lang); err != nil {
			return err
		}
	}
	return nil
}

// migrateBaseTablesForLang 为指定语言变体创建朝代、作者、体裁与诗词表，
// 以及它们的索引、物化的作品数与诗词总数。
func (db *DB) migrateBaseTablesForLang(lang Lang) error {
	dynastyTable := dynastiesTable(lang)
	authorTable := authorsTable(lang)
	poetryTypeTable := poetryTypesTable(lang)
	poemTable := poemsTable(lang)

	// 朝代表
	dynastySQL := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		name_en TEXT,
		start_year INTEGER,
		end_year INTEGER,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`, dynastyTable)
	if err := db.Exec(dynastySQL).Error; err != nil {
		return fmt.Errorf("failed to create %s: %w", dynastyTable, err)
	}

	// 作者表。
	//
	// poem_count 是物化出来的作品数：作者列表按作品数倒序分页，若在查询时用
	// LEFT JOIN poems + GROUP BY 现算，代价是一次全表聚合（30 万首语料上约 15~100ms），
	// 且与页码无关——每页都要重来一遍，也无法借助索引排序。
	// 存成列后配合 idx_..._poem_count 索引，排序与分页都能走索引。
	// 该列由 RefreshAuthorPoemCounts 在导入结束后重算，见其文档说明。
	authorSQL := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL,
		dynasty_id INTEGER,
		description TEXT,
		poem_count INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (dynasty_id) REFERENCES %s(id)
	)`, authorTable, dynastyTable)
	if err := db.Exec(authorSQL).Error; err != nil {
		return fmt.Errorf("failed to create %s: %w", authorTable, err)
	}
	// dynasty_id 索引
	db.Exec(fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s_dynasty ON %s(dynasty_id)", authorTable, authorTable))

	// 作者以「名字 + 朝代」区分：同名异人很常见（唐代张潮与清代《幽梦影》作者张潮，
	// 各朝代的「佚名」），源数据也是每个朝代各有一份作者表与小传。
	// 唯一性用独立的索引而不是列约束表达：老库的 name 列上仍带着 UNIQUE，
	// 在老库上补建这个索引同样成立，写入时的 ON CONFLICT (name, dynasty_id) 两边都能匹配。
	if err := db.Exec(fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%s_name_dynasty ON %s(name, dynasty_id)",
		authorTable, authorTable)).Error; err != nil {
		return fmt.Errorf("failed to create author name index on %s: %w", authorTable, err)
	}

	// 早于 poem_count 的库里没有这一列，补上。CREATE TABLE IF NOT EXISTS 对已存在的表
	// 是空操作，不会带来新列，因此必须显式 ALTER。
	if err := db.addAuthorPoemCountColumn(authorTable); err != nil {
		return err
	}

	// 作者列表的排序键。SQLite 支持带 DESC 的索引列，排序方向与查询一致才能免去 B 树倒序扫描；
	// 带上 id 是为了在作品数相同时有稳定的 tiebreaker，否则分页会重复和遗漏。
	db.Exec(fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s_poem_count ON %s(poem_count DESC, id ASC)",
		authorTable, authorTable))
	// 按朝代过滤的作者列表走这条
	db.Exec(fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s_dynasty_poem_count ON %s(dynasty_id, poem_count DESC, id ASC)",
		authorTable, authorTable))

	// 诗词体裁表
	poetryTypeSQL := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		id INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		category TEXT NOT NULL,
		lines INTEGER,
		chars_per_line INTEGER,
		description TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`, poetryTypeTable)
	if err := db.Exec(poetryTypeSQL).Error; err != nil {
		return fmt.Errorf("failed to create %s: %w", poetryTypeTable, err)
	}

	// 诗词表
	poemSQL := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		id INTEGER PRIMARY KEY,
		type_id INTEGER,
		title TEXT NOT NULL,
		content TEXT NOT NULL,
		content_hash TEXT,
		author_id INTEGER,
		dynasty_id INTEGER,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		anthology INTEGER NOT NULL DEFAULT 0,
		FOREIGN KEY (type_id) REFERENCES %s(id),
		FOREIGN KEY (author_id) REFERENCES %s(id),
		FOREIGN KEY (dynasty_id) REFERENCES %s(id)
	)`, poemTable, poetryTypeTable, authorTable, dynastyTable)
	if err := db.Exec(poemSQL).Error; err != nil {
		return fmt.Errorf("failed to create %s: %w", poemTable, err)
	}

	// 早于选本标记的库里没有这一列，补上后全为 0，搜索照常工作，只是不给名篇加分。
	// 列放在最后，与新建的表一致
	if err := db.addColumnIfMissing(poemTable, "anthology", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}

	// 诗词表索引
	db.Exec(fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s_author ON %s(author_id)", poemTable, poemTable))
	db.Exec(fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s_dynasty ON %s(dynasty_id)", poemTable, poemTable))
	// 复合索引，用于按体裁过滤与多体裁随机取词（type_id IN ... 叠加 id 范围查找）
	db.Exec(fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s_type_id ON %s(type_id, id)", poemTable, poemTable))
	// 旧库中多余的索引：SQLite 的索引都隐含 rowid，(type_id) 与上面的 (type_id, id) 完全等价；
	// 标题上的普通索引没有任何查询用到，标题检索走 FTS
	db.Exec(fmt.Sprintf("DROP INDEX IF EXISTS idx_%s_type", poemTable))
	db.Exec(fmt.Sprintf("DROP INDEX IF EXISTS idx_%s_title", poemTable))

	// 唯一索引只在导入时用来跳过重复记录，FinalizeImport 会把它连同 content_hash 列一起删掉；
	// 已收尾的库不能再建，否则服务每次启动都会在只读的发布库上把它重建一遍。
	// 唯一索引含作者：同文不同作者（《全唐诗》重出诗）各自保留。索引名带 _author，避免沿用旧库中不含作者的同名索引
	if !db.importFinalized() {
		db.Exec(fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS idx_%s_unique_author ON %s(title, content_hash, author_id)", poemTable, poemTable))
	}

	// 以下两项都依赖 poems 表，必须放在建表之后
	if err := db.migrateAuthorPoemCountTriggers(lang); err != nil {
		return err
	}

	return db.migratePoemCounter(lang)
}

// countersTable 保存物化的行数计数器，每行一个计数。
const countersTable = "counters"

// poemCounterName 返回某个语言变体下诗词总数计数器的名字。
func poemCounterName(lang Lang) string {
	return poemsTable(lang)
}

// migratePoemCounter 创建诗词总数的计数器及其同步触发器，并回填当前值。
//
// SQLite 没有 O(1) 的行数：COUNT(*) 必须扫完一整棵索引，代价随表大小增长，
// 而每个分页请求都要靠它算出 total/total_pages——第 1 页也照收。
// 30 万首的语料上实测：索引在 page cache 中时约 1ms，冷缓存时约 79ms，
// 而读计数器恒为 0.08ms 量级。
//
// 与之相对，带过滤的计数（按朝代/作者/体裁）走的是索引区间扫描，
// 代价随命中数而非表大小增长（实测 0.2~7ms），不值得为它们各自再维护一个计数器。
//
// 同步同样交给触发器而非由调用方在写完后重算：计数器与 poems 表在同一个数据库里，
// 导入进程与 API 进程各跑各的，只有把维护放进数据库本身，两边看到的才始终一致。
func (db *DB) migratePoemCounter(lang Lang) error {
	poemTable := poemsTable(lang)
	counter := poemCounterName(lang)

	createSQL := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		name TEXT PRIMARY KEY,
		value INTEGER NOT NULL DEFAULT 0
	)`, countersTable)
	if err := db.Exec(createSQL).Error; err != nil {
		return fmt.Errorf("failed to create %s: %w", countersTable, err)
	}

	triggers := []string{
		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %[1]s_counter_ai AFTER INSERT ON %[1]s BEGIN
			UPDATE %[2]s SET value = value + 1 WHERE name = %[3]q;
		END`, poemTable, countersTable, counter),

		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %[1]s_counter_ad AFTER DELETE ON %[1]s BEGIN
			UPDATE %[2]s SET value = value - 1 WHERE name = %[3]q;
		END`, poemTable, countersTable, counter),
	}

	for _, trigger := range triggers {
		if err := db.Exec(trigger).Error; err != nil {
			return fmt.Errorf("failed to create counter trigger on %s: %w", poemTable, err)
		}
	}

	return db.RefreshPoemCounter(lang)
}

// RefreshPoemCounter 依据 poems 表重算诗词总数计数器。
//
// 日常同步由 migratePoemCounter 建立的触发器负责，这里是全量重算：
// 供迁移时回填使用——此前的写入没有触发器可依。
func (db *DB) RefreshPoemCounter(lang Lang) error {
	err := db.Exec(fmt.Sprintf(
		`INSERT OR REPLACE INTO %s (name, value) VALUES (?, (SELECT COUNT(*) FROM %s))`,
		countersTable, poemsTable(lang),
	), poemCounterName(lang)).Error
	if err != nil {
		return fmt.Errorf("failed to refresh poem counter for %s: %w", lang, err)
	}

	db.invalidateCaches()
	return nil
}

// addAuthorPoemCountColumn 为早于该字段的数据库补上 authors.poem_count 列。
//
// 列补上时取值全为默认的 0，需要由 RefreshAuthorPoemCounts 回填；
// Migrate 会在建表完成后统一调用一次，因此这里只管加列。
func (db *DB) addAuthorPoemCountColumn(authorTable string) error {
	return db.addColumnIfMissing(authorTable, "poem_count", "INTEGER NOT NULL DEFAULT 0")
}

// addColumnIfMissing 在表里没有 column 时按 definition 补上。
// CREATE TABLE IF NOT EXISTS 对已存在的表是空操作，随版本新增的列只能这样补。
func (db *DB) addColumnIfMissing(table, column, definition string) error {
	var columnCount int64
	if err := db.Raw(fmt.Sprintf(
		`SELECT count(*) FROM pragma_table_info(%q) WHERE name = ?`, table,
	), column).Scan(&columnCount).Error; err != nil {
		return fmt.Errorf("failed to inspect columns of %s: %w", table, err)
	}
	if columnCount > 0 {
		return nil
	}

	if err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)).Error; err != nil {
		return fmt.Errorf("failed to add %s to %s: %w", column, table, err)
	}
	return nil
}

// migrateAuthorPoemCountTriggers 创建让 authors.poem_count 与 poems 保持同步的触发器，
// 并回填一次已有数据。
//
// 与 FTS 索引一样，同步交给触发器而不是由调用方记得在写完后重算：物化值一旦可能过期，
// 每个写入路径（含测试与将来新增的导入方式）都得背上这个负担，漏一处就是静默错误的数据。
// 增量维护的代价是每次 poems 写入多一条走主键的 UPDATE，相比同一批触发器里
// FTS trigram 索引的写入可以忽略。
func (db *DB) migrateAuthorPoemCountTriggers(lang Lang) error {
	authorTable := authorsTable(lang)
	poemTable := poemsTable(lang)

	// author_id 可为 NULL（佚名等），此时 WHERE id = NULL 匹配不到任何行，
	// 正是想要的行为：无归属的诗词不计入任何作者。
	triggers := []string{
		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %[2]s_author_count_ai AFTER INSERT ON %[2]s BEGIN
			UPDATE %[1]s SET poem_count = poem_count + 1 WHERE id = new.author_id;
		END`, authorTable, poemTable),

		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %[2]s_author_count_ad AFTER DELETE ON %[2]s BEGIN
			UPDATE %[1]s SET poem_count = poem_count - 1 WHERE id = old.author_id;
		END`, authorTable, poemTable),

		// 仅在归属发生变化时才动计数，避免每次改标题都白白更新两行
		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %[2]s_author_count_au AFTER UPDATE ON %[2]s
		WHEN old.author_id IS NOT new.author_id BEGIN
			UPDATE %[1]s SET poem_count = poem_count - 1 WHERE id = old.author_id;
			UPDATE %[1]s SET poem_count = poem_count + 1 WHERE id = new.author_id;
		END`, authorTable, poemTable),
	}

	for _, trigger := range triggers {
		if err := db.Exec(trigger).Error; err != nil {
			return fmt.Errorf("failed to create poem_count trigger on %s: %w", poemTable, err)
		}
	}

	return db.RefreshAuthorPoemCounts(lang)
}

// RefreshAuthorPoemCounts 依据 poems 表重算 authors.poem_count。
//
// 日常同步由 migrateAuthorPoemCountTriggers 建立的触发器负责，这里是全量重算：
// 供迁移时回填使用——刚补上该列的旧库取值全为 0，且此前的写入没有触发器可依。
func (db *DB) RefreshAuthorPoemCounts(lang Lang) error {
	authorTable := authorsTable(lang)
	poemTable := poemsTable(lang)

	err := db.Exec(fmt.Sprintf(`UPDATE %[1]s SET poem_count = (
		SELECT COUNT(*) FROM %[2]s WHERE %[2]s.author_id = %[1]s.id
	)`, authorTable, poemTable)).Error
	if err != nil {
		return fmt.Errorf("failed to refresh poem_count on %s: %w", authorTable, err)
	}

	db.invalidateCaches()
	return nil
}

// contentTextExpr 是从 %s.content 这个 JSON 数组中取出各段落拼接而成的纯文本，
// 即 FTS 表的 content_text 列。索引（以及针对它的 LIKE 查询）匹配的因此是可读正文，
// 而非 JSON 里的引号与逗号。建索引、读回原文与发布检查必须用同一个表达式。
const contentTextExpr = `(SELECT COALESCE(group_concat(value, ''), '') FROM json_each(%s.content))`

// migrateFtsForLang 创建支撑全文检索的 FTS5 虚拟表及其同步触发器，
// 若表是本次新建的，还会做一次数据回填。
//
// 索引是 external-content 的：FTS 表只存 trigram 索引，不另存一份被索引的文本，
// 需要原文时（LIKE 对候选行的复核、不足三个字时的整表扫描）经视图从 poems 表读回。
// content_text 不是 poems 表上的列，而是由 JSON 数组形式的 poems.content 拼接出来的，
// 所以内容表指向一个算出它的视图，而不是 poems 表本身。
// 自己存一份文本的话，37 万首的语料上每个语言变体要多占约 80MB。
//
// 代价是索引与原文的一致性完全靠下面的触发器维护：external-content 表删除、更新时
// 必须把当初索引的原文原样交还给 FTS5，它才知道该去掉哪些词条。
//
// 早于这一改动的库里是自己存文本的表，CREATE ... IF NOT EXISTS 不会动它；
// 两种表查询方式相同，只有触发器的写法不同，按表的实际形态选用。
//
// 分词器选用 trigram 而非默认的 unicode61：中文没有空格作词边界，
// 标准分词器无法有效切分。trigram 索引让 `col LIKE '%...%'` 这类任意子串查询
// 也能走 FTS 索引加速（含单字、双字中文词），同时完全保持 SearchPoems
// 对外暴露的子串匹配语义。
func (db *DB) migrateFtsForLang(lang Lang) error {
	poemTable := poemsTable(lang)
	ftsTable := poemsFtsTable(lang)
	sourceView := poemsFtsSourceView(lang)

	// 判断该表是首次创建（需要一次性回填），还是已经存在（已由触发器增量同步，每次 Migrate 都重建纯属浪费）
	var existingCount int64
	if err := db.Raw(
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, ftsTable,
	).Scan(&existingCount).Error; err != nil {
		return fmt.Errorf("failed to check for existing %s: %w", ftsTable, err)
	}

	if existingCount == 0 {
		if err := db.createFts(poemTable, ftsTable, sourceView); err != nil {
			return err
		}
	}

	external, err := db.ftsIsExternalContent(ftsTable)
	if err != nil {
		return err
	}
	for _, trigger := range ftsSyncTriggers(poemTable, ftsTable, external) {
		if err := db.Exec(trigger).Error; err != nil {
			return fmt.Errorf("failed to create sync trigger for %s: %w", ftsTable, err)
		}
	}

	// 仅在首次创建时回填：已有数据早于触发器存在，需要补进索引；
	// 而此前已存在的表本身就是最新的，没必要在每次迁移时都做一遍全量重建。
	//
	// 不用 FTS5 内置的 'rebuild'：它读内容表的那条语句不允许访问虚拟表，
	// 而视图里的 json_each 正是虚拟表，会报 "no such table: main.json_each"。
	if existingCount == 0 {
		backfillSQL := fmt.Sprintf(`INSERT INTO %[1]s(rowid, title, content_text)
			SELECT id, title, `+fmt.Sprintf(contentTextExpr, poemTable)+`
			FROM %[2]s`, ftsTable, poemTable)
		if err := db.Exec(backfillSQL).Error; err != nil {
			return fmt.Errorf("failed to backfill %s: %w", ftsTable, err)
		}
	}

	return nil
}

// createFts 新建 external-content 的 FTS 表，以及它读回原文所用的视图。
func (db *DB) createFts(poemTable, ftsTable, sourceView string) error {
	// 表不在而同步触发器还在时（表被单独删掉过），留下的可能是为自己存文本的表写的触发器，
	// 用在新表上会弄坏索引，先清掉，随后按新表的形态重建
	for _, suffix := range []string{"ai", "ad", "au"} {
		if err := db.Exec(fmt.Sprintf("DROP TRIGGER IF EXISTS %s_fts_%s", poemTable, suffix)).Error; err != nil {
			return fmt.Errorf("failed to drop stale sync trigger for %s: %w", ftsTable, err)
		}
	}

	viewSQL := fmt.Sprintf(`CREATE VIEW IF NOT EXISTS %[1]s AS
		SELECT id, title, `+fmt.Sprintf(contentTextExpr, poemTable)+` AS content_text
		FROM %[2]s`, sourceView, poemTable)
	if err := db.Exec(viewSQL).Error; err != nil {
		return fmt.Errorf("failed to create %s: %w", sourceView, err)
	}

	// detail=none 不记录每个 trigram 出现在哪一列、哪个位置，只记录出现在哪些行。
	// 位置信息只有 MATCH 短语查询用得上，而这里只用 LIKE/GLOB：FTS5 先用 trigram 筛出候选行，
	// 再由 SQLite 对列值本身做一次 LIKE，结果与 detail=full 完全相同，
	// 只是候选行可能略多（三个字分散在标题和正文里的行也算候选）。
	// 37 万首的语料上，索引从每个语言变体约 209MB 降到 122MB，查询耗时没有可见变化。
	// columnsize=0 省掉记录每列 token 数的 docsize 表，它只服务于 bm25 排序，这里同样用不上。
	ftsSQL := fmt.Sprintf(`CREATE VIRTUAL TABLE %s USING fts5(
		title,
		content_text,
		tokenize='trigram',
		detail=none,
		columnsize=0,
		content=%s,
		content_rowid='id'
	)`, ftsTable, sourceView)
	if err := db.Exec(ftsSQL).Error; err != nil {
		return fmt.Errorf(
			"failed to create %s (requires SQLite built with FTS5 support, e.g. the sqlite_fts5 build tag): %w",
			ftsTable, err,
		)
	}
	return nil
}

// ftsIsExternalContent 判断 FTS 表是 external-content 的，还是早先那种自己存文本的。
func (db *DB) ftsIsExternalContent(ftsTable string) (bool, error) {
	var n int64
	err := db.Raw(
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE '%content=%'`, ftsTable,
	).Scan(&n).Error
	if err != nil {
		return false, fmt.Errorf("failed to inspect %s: %w", ftsTable, err)
	}
	return n > 0, nil
}

// ftsSyncTriggers 返回让 FTS 索引跟随 poems 表每次 INSERT/UPDATE/DELETE
// （含 loader 使用的 ON CONFLICT upsert）变化的触发器。
func ftsSyncTriggers(poemTable, ftsTable string, external bool) []string {
	insert := fmt.Sprintf(`INSERT INTO %s(rowid, title, content_text)
			VALUES (new.id, new.title, `+fmt.Sprintf(contentTextExpr, "new")+`);`, ftsTable)

	// 自己存文本的表按 rowid 普通 DELETE 即可，FTS5 自己读得到要去掉的原文，
	// 更新也不必区分改了哪一列
	remove := fmt.Sprintf(`DELETE FROM %s WHERE rowid = old.id;`, ftsTable)
	updateOf := ""
	if external {
		// external-content 表没有原文可读（此时 poems 里的行已经是改后的样子），
		// 要用 'delete' 命令把旧值原样传回去。与索引无关的列变化不必经这一趟
		remove = fmt.Sprintf(`INSERT INTO %[1]s(%[1]s, rowid, title, content_text)
			VALUES ('delete', old.id, old.title, `+fmt.Sprintf(contentTextExpr, "old")+`);`, ftsTable)
		updateOf = " OF id, title, content"
	}

	return []string{
		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s_fts_ai AFTER INSERT ON %s BEGIN
			%s
		END`, poemTable, poemTable, insert),
		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s_fts_ad AFTER DELETE ON %s BEGIN
			%s
		END`, poemTable, poemTable, remove),
		fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s_fts_au AFTER UPDATE%s ON %s BEGIN
			%s
			%s
		END`, poemTable, updateOf, poemTable, remove, insert),
	}
}

// insertInitialDataForLang 为指定语言变体写入朝代、体裁等初始数据。
func (db *DB) insertInitialDataForLang(lang Lang) error {
	dynastyTable := dynastiesTable(lang)
	poetryTypeTable := poetryTypesTable(lang)

	// 把 SQL 中的表名替换为该变体的表名，繁体库还需做简转繁
	dynastiesSQL := strings.ReplaceAll(InitialDynastiesSQL, "dynasties", dynastyTable)
	poetryTypesSQL := strings.ReplaceAll(InitialPoetryTypesSQL, "poetry_types", poetryTypeTable)

	if lang == LangHant {
		var err error
		dynastiesSQL, err = convertSQLToTraditional(dynastiesSQL)
		if err != nil {
			return fmt.Errorf("failed to convert dynasties SQL: %w", err)
		}
		poetryTypesSQL, err = convertSQLToTraditional(poetryTypesSQL)
		if err != nil {
			return fmt.Errorf("failed to convert poetry types SQL: %w", err)
		}
	}

	// 写入朝代数据
	if err := db.Exec(dynastiesSQL).Error; err != nil {
		return fmt.Errorf("failed to insert dynasties: %w", err)
	}

	// 写入体裁数据
	if err := db.Exec(poetryTypesSQL).Error; err != nil {
		return fmt.Errorf("failed to insert poetry types: %w", err)
	}

	return nil
}

// convertSQLToTraditional 把 SQL 语句中的中文转为繁体，
// 只转换单引号内的字符串字面量，保证 SQL 语法本身不受影响。
func convertSQLToTraditional(sql string) (string, error) {
	// 以单引号切分，奇数下标的片段即字符串字面量内部
	parts := strings.Split(sql, "'")

	for i := range parts {
		if i%2 == 1 {
			converted, err := classifier.ToTraditional(parts[i])
			if err != nil {
				return "", err
			}
			parts[i] = converted
		}
	}

	return strings.Join(parts, "'"), nil
}

// Close 关闭数据库连接。
func (db *DB) Close() error {
	sqlDB, err := db.DB.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}
