package gowk

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

// openTestSQLiteHandle 按与生产相同的 DSN 规则打开一对读写句柄，不触碰全局单例。
// 这样各用例互不干扰，也不依赖 initSQLite 的 sync.Once。
func openTestSQLiteHandle(t *testing.T, path string, readConns int) sqlHandle {
	t.Helper()

	writeDSN, err := sqliteDSN(path, "immediate", false)
	if err != nil {
		t.Fatalf("构建写 DSN 失败: %v", err)
	}
	write, err := openSQLite("test-write", writeDSN, 1)
	if err != nil {
		t.Fatalf("打开写句柄失败: %v", err)
	}

	readDSN, err := sqliteDSN(path, "", true)
	if err != nil {
		write.Close()
		t.Fatalf("构建读 DSN 失败: %v", err)
	}
	read, err := openSQLite("test-read", readDSN, readConns)
	if err != nil {
		write.Close()
		t.Fatalf("打开读池失败: %v", err)
	}

	t.Cleanup(func() {
		_ = read.Close()
		_ = write.Close()
	})
	return sqlHandle{write: write, read: read}
}

// TestSQLiteDSNPathEscaping 覆盖路径里的 URI 元字符。
// 若把路径直接拼进 "file:%s?...", '#' 之后会被当作 fragment 丢弃，
// 库会被静默建到别的文件名上——这里逐个断言文件确实落在原路径。
func TestSQLiteDSNPathEscaping(t *testing.T) {
	names := []string{
		"plain.db",
		"with space.db",
		"a#b.db",
		"a?b.db",
		"a&b=c.db",
		"a%20b.db",
		"中文库.db",
	}

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			dsn, err := sqliteDSN(path, "immediate", false)
			if err != nil {
				t.Fatalf("sqliteDSN 失败: %v", err)
			}

			db, err := sql.Open("sqlite", dsn)
			if err != nil {
				t.Fatalf("打开失败: %v", err)
			}
			db.SetMaxOpenConns(1)
			if _, err := db.Exec(`CREATE TABLE probe (id INTEGER PRIMARY KEY)`); err != nil {
				db.Close()
				t.Fatalf("建表失败（DSN=%s）: %v", dsn, err)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("关闭失败: %v", err)
			}

			if _, err := os.Stat(path); err != nil {
				t.Fatalf("数据库未落在 %q: %v", path, err)
			}
		})
	}
}

// TestSQLiteDSNReadOnlyFlag 确认读池 DSN 带 query_only，写句柄不带。
func TestSQLiteDSNReadOnlyFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flags.db")

	readDSN, err := sqliteDSN(path, "", true)
	if err != nil {
		t.Fatalf("sqliteDSN 失败: %v", err)
	}
	if !strings.Contains(readDSN, "query_only") {
		t.Errorf("读池 DSN 缺少 query_only: %s", readDSN)
	}

	writeDSN, err := sqliteDSN(path, "immediate", false)
	if err != nil {
		t.Fatalf("sqliteDSN 失败: %v", err)
	}
	if strings.Contains(writeDSN, "query_only") {
		t.Errorf("写句柄 DSN 不应带 query_only: %s", writeDSN)
	}
	if !strings.Contains(writeDSN, "_txlock=immediate") {
		t.Errorf("写句柄 DSN 缺少 _txlock=immediate: %s", writeDSN)
	}
}

// TestSQLiteIsReadOnly 固化的路由判断预期。
// 核心是 INSERT/UPDATE/DELETE ... RETURNING 虽然返回结果集，但必须走写连接。
func TestSQLiteIsReadOnly(t *testing.T) {
	cases := []struct {
		sql  string
		want bool
		note string
	}{
		{`SELECT 1`, true, "普通查询"},
		{"  \n\tselect * from t", true, "前导空白 + 小写"},
		{"-- 注释\nSELECT 1", true, "行注释"},
		{"/* 块注释 */ SELECT 1", true, "块注释"},
		{`EXPLAIN QUERY PLAN SELECT 1`, true, "EXPLAIN"},
		{`VALUES (1), (2)`, true, "VALUES"},
		{`WITH x AS (SELECT 1) SELECT * FROM x`, true, "只读 CTE"},
		{`INSERT INTO t (a) VALUES (1)`, false, "无结果集的写"},
		{`INSERT INTO t (a) VALUES (1) RETURNING id`, false, "RETURNING 写"},
		{`UPDATE t SET a = 1 RETURNING id`, false, "UPDATE RETURNING"},
		{`DELETE FROM t WHERE id = 1`, false, "DELETE"},
		{`REPLACE INTO t (id) VALUES (1)`, false, "REPLACE"},
		{`PRAGMA journal_mode`, false, "PRAGMA 保守走写"},
		{`CREATE TABLE t (id INTEGER)`, false, "DDL"},
		{`WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x`, false, "CTE 内藏写"},
		{`WITH deleted AS (SELECT 1) SELECT * FROM deleted`, true, "CTE 名含 delete 不算写关键字"},
	}

	for _, c := range cases {
		if got := sqliteIsReadOnly(c.sql); got != c.want {
			t.Errorf("sqliteIsReadOnly(%q) = %v, want %v（%s）", c.sql, got, c.want, c.note)
		}
	}
}

// TestSQLiteHasWriteKeyword 确认按单词边界匹配，列名不会被误认为写关键字。
func TestSQLiteHasWriteKeyword(t *testing.T) {
	cases := []struct {
		s    string
		want bool
	}{
		{"SELECT * FROM t", false},
		{"last_updated > 1", false},
		{"deleted_at IS NULL", false},
		{"a.insert_id", false},
		{"INSERT INTO t", true},
		{"update t set a=1", true},
		{"x delete y", true},
		{"x returning y", true},
		{"xreplacey", false},
	}
	for _, c := range cases {
		if got := sqliteHasWriteKeyword(c.s); got != c.want {
			t.Errorf("sqliteHasWriteKeyword(%q) = %v, want %v", c.s, got, c.want)
		}
	}
}

// TestSQLiteQueryRouting 验证 sqlc 风格的 "INSERT ... RETURNING" 经 QueryRow
// 仍能正确写入并返回结果，而不会被错误地送进只读池。
func TestSQLiteQueryRouting(t *testing.T) {
	ctx := context.Background()
	h := openTestSQLiteHandle(t, filepath.Join(t.TempDir(), "routing.db"), 4)

	if _, err := h.Exec(ctx, `CREATE TABLE item (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	// 等价于 sqlc :one 生成的 INSERT ... RETURNING。
	for i := 1; i <= 5; i++ {
		var id int64
		if err := h.QueryRow(ctx, `INSERT INTO item (name) VALUES (?) RETURNING id`, fmt.Sprintf("n%d", i)).Scan(&id); err != nil {
			t.Fatalf("第 %d 次 INSERT RETURNING 失败: %v", i, err)
		}
		if id != int64(i) {
			t.Fatalf("第 %d 次返回 id = %d, want %d", i, id, i)
		}
	}

	var n int
	if err := h.QueryRow(ctx, `SELECT count(*) FROM item`).Scan(&n); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if n != 5 {
		t.Fatalf("行数 = %d, want 5", n)
	}

	// UPDATE ... RETURNING 同样走写连接。
	var name string
	if err := h.QueryRow(ctx, `UPDATE item SET name = 'changed' WHERE id = 1 RETURNING name`).Scan(&name); err != nil {
		t.Fatalf("UPDATE RETURNING 失败: %v", err)
	}
	if name != "changed" {
		t.Fatalf("name = %q, want changed", name)
	}

	// 读池是硬只读：漏判时立即报错，而不是悄悄抢文件锁。
	if _, err := h.read.ExecContext(ctx, `INSERT INTO item (name) VALUES ('x')`); err == nil {
		t.Fatal("读池竟然允许写入")
	} else if !strings.Contains(strings.ToLower(err.Error()), "readonly") {
		t.Fatalf("读池写入的错误不是只读错误: %v", err)
	}
}

// TestSQLiteReadNotBlockedByWriteTx 验证写事务未提交时，读不会被阻塞，
// 且只看到已提交的数据。这是读写分离的全部意义；若退化成单连接，这里会卡到 busy_timeout。
func TestSQLiteReadNotBlockedByWriteTx(t *testing.T) {
	ctx := context.Background()
	h := openTestSQLiteHandle(t, filepath.Join(t.TempDir(), "rwtx.db"), 4)

	if _, err := h.Exec(ctx, `CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	tx, err := h.Begin(ctx)
	if err != nil {
		t.Fatalf("开启事务失败: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // 显式提交后回滚是空操作
	if _, err := tx.Exec(ctx, `INSERT INTO kv (k, v) VALUES ('a', '1')`); err != nil {
		t.Fatalf("事务内写入失败: %v", err)
	}

	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	var n int
	if err := h.QueryRow(readCtx, `SELECT count(*) FROM kv`).Scan(&n); err != nil {
		t.Fatalf("事务未提交时的读失败: %v", err)
	}
	elapsed := time.Since(start)
	if n != 0 {
		t.Fatalf("读到了未提交数据: count = %d", n)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("读被写事务阻塞了 %v", elapsed)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	if err := h.QueryRow(ctx, `SELECT count(*) FROM kv`).Scan(&n); err != nil {
		t.Fatalf("提交后读失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("提交后 count = %d, want 1", n)
	}
}

// TestSQLiteTxVisibility 验证事务内读写一体：读得到自己的写，回滚后对外不可见。
func TestSQLiteTxVisibility(t *testing.T) {
	ctx := context.Background()
	h := openTestSQLiteHandle(t, filepath.Join(t.TempDir(), "txvis.db"), 4)

	if _, err := h.Exec(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	tx, err := h.Begin(ctx)
	if err != nil {
		t.Fatalf("开启事务失败: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO t (id) VALUES (1)`); err != nil {
		t.Fatalf("事务内写入失败: %v", err)
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("事务内读失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("事务内 count = %d, want 1", n)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("回滚失败: %v", err)
	}

	if err := h.QueryRow(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("回滚后读失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("回滚后 count = %d, want 0", n)
	}
}

// TestSQLiteConcurrentWritesAndReads 是并发压测：写全部经单连接排队，
// 读并发进行，整个过程中不应出现 database is locked。
func TestSQLiteConcurrentWritesAndReads(t *testing.T) {
	ctx := context.Background()
	h := openTestSQLiteHandle(t, filepath.Join(t.TempDir(), "concurrent.db"), 8)

	if _, err := h.Exec(ctx, `CREATE TABLE c (id INTEGER PRIMARY KEY AUTOINCREMENT, worker INTEGER, note TEXT)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	const writers, writesEach, readers = 10, 3, 16

	var wg sync.WaitGroup
	errCh := make(chan error, writers*(writesEach+1)+readers)

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < writesEach; i++ {
				// 交替覆盖 Exec 与 QueryRow（RETURNING）两条写入路径。
				if i%2 == 0 {
					var id int64
					if err := h.QueryRow(ctx, `INSERT INTO c (worker, note) VALUES (?, ?) RETURNING id`, w, "q").Scan(&id); err != nil {
						errCh <- fmt.Errorf("worker %d RETURNING 写失败: %w", w, err)
						return
					}
					continue
				}
				if _, err := h.Exec(ctx, `INSERT INTO c (worker, note) VALUES (?, ?)`, w, "e"); err != nil {
					errCh <- fmt.Errorf("worker %d Exec 写失败: %w", w, err)
					return
				}
			}
		}(w)
	}

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				var n int
				if err := h.QueryRow(ctx, `SELECT count(*) FROM c`).Scan(&n); err != nil {
					errCh <- fmt.Errorf("并发读失败: %w", err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	var n int
	if err := h.QueryRow(ctx, `SELECT count(*) FROM c`).Scan(&n); err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if want := writers * writesEach; n != want {
		t.Fatalf("行数 = %d, want %d", n, want)
	}
}

// withGlobalSQLite 把全局驱动切到 SQLite 并指向临时库，用于测试依赖全局单例的迁移路径。
// 只应串行使用；结束时完整恢复，避免污染其他测试。
func withGlobalSQLite(t *testing.T, path string) {
	t.Helper()

	prevDriver, prevPath, prevConns := dbDriver, sqlitePath, sqliteReadConns
	t.Cleanup(func() {
		closeSQLite()
		defaultSQLiteWrite.Store(nil)
		defaultSQLiteRead.Store(nil)
		sqliteInitOnce = sync.Once{}
		sqliteInitErr = nil
		dbDriver, sqlitePath, sqliteReadConns = prevDriver, prevPath, prevConns
	})

	dbDriver = DBKindSQLite
	sqlitePath = path
	sqliteReadConns = 2
	sqliteInitOnce = sync.Once{}
	sqliteInitErr = nil
}

// setTestSQLiteMigrations 用内存文件系统替换迁移来源，结束时恢复。
func setTestSQLiteMigrations(t *testing.T, files map[string]string) {
	t.Helper()

	prevSQLite := sqliteMigrationSources
	prevPG := migrationSources
	t.Cleanup(func() {
		sqliteMigrationSources = prevSQLite
		migrationSources = prevPG
	})

	fsys := fstest.MapFS{}
	for name, body := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(body)}
	}
	migrationSources = nil
	sqliteMigrationSources = []migrationSource{{fsys: fsys, dir: "."}}
}

// TestSQLiteMigrationRollbackAndRetry 验证迁移失败时整体回滚（连迁移表一起），
// 修正后重新执行能完整应用，重复执行幂等。
func TestSQLiteMigrationRollbackAndRetry(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migrate.db")
	withGlobalSQLite(t, path)

	setTestSQLiteMigrations(t, map[string]string{
		"0001_baseline.sql": `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`,
		"0002_bad.sql":      `CREATE TABLE t2 (id INTEGER); INSERT INTO t2 (nope) VALUES (1);`,
	})

	if err := runMigrations(ctx); err == nil {
		t.Fatal("含错误语句的迁移竟然成功了")
	}

	db := SQLite(ctx)
	if db == nil {
		t.Fatal("SQLite 句柄为空")
	}
	// 事务整体回滚：不仅 t2 不该存在，先执行的 t1 和迁移表本身也不该留下。
	for _, table := range []string{"t1", "t2", migrationsTable} {
		if tableExistsSQLite(t, db, table) {
			t.Errorf("迁移失败后表 %q 仍然存在，说明没有整体回滚", table)
		}
	}

	// 修正迁移后重试。
	setTestSQLiteMigrations(t, map[string]string{
		"0001_baseline.sql": `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`,
	})
	if err := runMigrations(ctx); err != nil {
		t.Fatalf("修正后重试失败: %v", err)
	}
	if !tableExistsSQLite(t, db, "t1") {
		t.Fatal("重试后 t1 不存在")
	}
	if !tableExistsSQLite(t, db, migrationsTable) {
		t.Fatal("重试后迁移表不存在")
	}

	// 再跑一次应幂等。
	if err := runMigrations(ctx); err != nil {
		t.Fatalf("重复执行迁移失败: %v", err)
	}
}

func tableExistsSQLite(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		t.Fatalf("查询表 %q 是否存在失败: %v", name, err)
	}
	return n > 0
}

// TestSQLiteMigrationSkipsForeignSource 确认只注册 PG 迁移却跑在 SQLite 上时，
// 不会误把 PG 方言的 SQL 执行到 SQLite（返回 nil 由调用方识别为"无迁移"）。
func TestSQLiteMigrationSkipsForeignSource(t *testing.T) {
	ctx := context.Background()
	withGlobalSQLite(t, filepath.Join(t.TempDir(), "foreign.db"))

	prevPG := migrationSources
	prevSQLite := sqliteMigrationSources
	t.Cleanup(func() {
		migrationSources = prevPG
		sqliteMigrationSources = prevSQLite
	})
	migrationSources = []migrationSource{{
		fsys: fstest.MapFS{"0001_pg.sql": {Data: []byte(`CREATE TABLE pg_only (id bigserial PRIMARY KEY);`)}},
		dir:  ".",
	}}
	sqliteMigrationSources = nil

	if err := runMigrations(ctx); err != nil {
		t.Fatalf("驱动与迁移来源不匹配时不应报错: %v", err)
	}
	if tableExistsSQLite(t, SQLite(ctx), "pg_only") {
		t.Fatal("PG 迁移被错误地在 SQLite 上执行了")
	}
}

// TestResolveDBDriver 固化驱动推导规则：显式指定优先，未指定时按 DSN 是否为空决定。
func TestResolveDBDriver(t *testing.T) {
	cases := []struct {
		explicit string
		dsn      string
		enabled  bool
		want     DBKind
	}{
		{"", "", true, DBKindSQLite},
		{"", "postgres://x", true, DBKindPostgres},
		{"sqlite", "postgres://x", true, DBKindSQLite},
		{"postgres", "", true, DBKindPostgres},
		{" PG ", "", true, DBKindPostgres},
		{"", "postgres://x", false, DBKindNone},
		{"none", "postgres://x", true, DBKindNone},
		{"bogus", "", true, DBKind("invalid")},
	}
	for _, c := range cases {
		if got := resolveDBDriver(c.explicit, c.dsn, c.enabled); got != c.want {
			t.Errorf("resolveDBDriver(%q, %q, %v) = %q, want %q", c.explicit, c.dsn, c.enabled, got, c.want)
		}
	}
}

// TestSQLiteQuerierWithoutTx 确认未开事务时 Querier 直接返回句柄而非报错。
func TestSQLiteQuerierWithoutTx(t *testing.T) {
	ctx := context.Background()
	withGlobalSQLite(t, filepath.Join(t.TempDir(), "querier.db"))

	q, err := Querier(ctx)
	if err != nil {
		t.Fatalf("Querier 失败: %v", err)
	}
	if q == nil {
		t.Fatal("Querier 返回 nil")
	}
	if _, err := q.Exec(ctx, `CREATE TABLE probe (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("通过 Querier 建表失败: %v", err)
	}

	var one int
	if err := q.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
		t.Fatalf("通过 Querier 查询失败: %v", err)
	}
	if one != 1 {
		t.Fatalf("SELECT 1 返回 %d", one)
	}

	// 事务内 Querier 应切到事务连接。
	tx := &Transaction{Begin: true}
	txCtx := context.WithValue(ctx, TRANSACTION, tx)
	qtx, err := Querier(txCtx)
	if err != nil {
		t.Fatalf("事务内 Querier 失败: %v", err)
	}
	if _, ok := qtx.(sqlTxAdapter); !ok {
		t.Fatalf("事务内 Querier 返回 %T, want sqlTxAdapter", qtx)
	}
	Commit(txCtx)
	if tx.Begin {
		t.Fatal("提交后事务仍处于开启状态")
	}
}

// TestSQLiteHandlePing 确认读写两个句柄都可用，任一不可用应报错。
func TestSQLiteHandlePing(t *testing.T) {
	ctx := context.Background()
	h := openTestSQLiteHandle(t, filepath.Join(t.TempDir(), "ping.db"), 2)
	if err := h.Ping(ctx); err != nil {
		t.Fatalf("Ping 失败: %v", err)
	}
	if h.Kind() != DBKindSQLite {
		t.Fatalf("Kind = %q", h.Kind())
	}
}

// TestSQLiteUnavailableErrors 确认没有初始化时返回明确的错误而不是 panic。
func TestSQLiteUnavailableErrors(t *testing.T) {
	prevDriver := dbDriver
	t.Cleanup(func() { dbDriver = prevDriver })
	dbDriver = DBKindNone

	if h := Handle(context.Background()); h != nil {
		t.Fatalf("无数据库时 Handle 应返回 nil，得到 %T", h)
	}
	if _, err := Querier(context.Background()); err == nil {
		t.Fatal("无数据库时 Querier 应返回错误")
	}
}

// TestSQLiteMigrationChecksumMismatch 验证已应用迁移文件内容被改动时 fail-fast。
func TestSQLiteMigrationChecksumMismatch(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migrate.db")
	withGlobalSQLite(t, path)

	bodyV1 := `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`
	setTestSQLiteMigrations(t, map[string]string{"0001_baseline.sql": bodyV1})
	if err := runMigrations(ctx); err != nil {
		t.Fatalf("首次迁移失败: %v", err)
	}

	// 版本号不变，改动 SQL 内容。
	setTestSQLiteMigrations(t, map[string]string{"0001_baseline.sql": bodyV1 + ` CREATE TABLE injected (x INTEGER);`})
	err := runMigrations(ctx)
	if err == nil {
		t.Fatal("改动已应用迁移后竟然没有报错")
	}
	if !strings.Contains(err.Error(), "内容已被修改") {
		t.Errorf("错误信息未指出内容被修改: %v", err)
	}
}

// TestSQLiteMigrationChecksumBackfill 验证存量记录（无 checksum）首次运行时回填，
// 且之后内容被改动能被检出。
func TestSQLiteMigrationChecksumBackfill(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migrate.db")
	withGlobalSQLite(t, path)

	body := `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`
	setTestSQLiteMigrations(t, map[string]string{"0001_baseline.sql": body})
	if err := runMigrations(ctx); err != nil {
		t.Fatalf("首次迁移失败: %v", err)
	}

	db := SQLite(ctx)
	// 抹掉 checksum，模拟升级前的存量记录。
	if _, err := db.ExecContext(ctx, "UPDATE "+migrationsTable+" SET checksum = NULL WHERE version = 1"); err != nil {
		t.Fatalf("清空 checksum 失败: %v", err)
	}

	// 再次运行应回填而非报错。
	if err := runMigrations(ctx); err != nil {
		t.Fatalf("存量回填时报错: %v", err)
	}
	var cs string
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM "+migrationsTable+" WHERE version = 1").Scan(&cs); err != nil {
		t.Fatalf("读取 checksum 失败: %v", err)
	}
	if cs == "" {
		t.Fatal("存量记录的 checksum 未被回填")
	}
	if len(cs) != 64 { // sha256 十六进制 64 位
		t.Errorf("checksum 长度 = %d，期望 64", len(cs))
	}

	// 回填后再改内容，应被检出。
	setTestSQLiteMigrations(t, map[string]string{"0001_baseline.sql": body + ` DROP TABLE t1;`})
	if err := runMigrations(ctx); err == nil {
		t.Fatal("回填后改动内容竟然没有报错")
	}
}

// TestSQLiteMigrationChecksumNewAndIdempotent 验证新迁移写入 checksum，重复执行幂等。
func TestSQLiteMigrationChecksumNewAndIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migrate.db")
	withGlobalSQLite(t, path)

	setTestSQLiteMigrations(t, map[string]string{
		"0001_baseline.sql": `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`,
	})
	if err := runMigrations(ctx); err != nil {
		t.Fatalf("首次迁移失败: %v", err)
	}
	if err := runMigrations(ctx); err != nil {
		t.Fatalf("重复迁移失败: %v", err)
	}

	db := SQLite(ctx)
	var n int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM "+migrationsTable+" WHERE version = 1 AND checksum != ''").Scan(&n); err != nil {
		t.Fatalf("查询 checksum 记录失败: %v", err)
	}
	if n != 1 {
		t.Errorf("带 checksum 的记录数 = %d，期望 1", n)
	}
}

// TestSQLiteMigrationFileRemoved 验证已应用的迁移文件被删除时 fail-fast。
func TestSQLiteMigrationFileRemoved(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "migrate.db")
	withGlobalSQLite(t, path)

	setTestSQLiteMigrations(t, map[string]string{
		"0001_baseline.sql": `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`,
		"0002_extra.sql":    `CREATE TABLE t2 (id INTEGER PRIMARY KEY);`,
	})
	if err := runMigrations(ctx); err != nil {
		t.Fatalf("首次迁移失败: %v", err)
	}

	// 删掉已应用的 0002 文件，只留 0001。
	setTestSQLiteMigrations(t, map[string]string{
		"0001_baseline.sql": `CREATE TABLE t1 (id INTEGER PRIMARY KEY);`,
	})
	err := runMigrations(ctx)
	if err == nil {
		t.Fatal("删除已应用迁移文件后竟然没有报错")
	}
	if !strings.Contains(err.Error(), "找不到对应的迁移文件") {
		t.Errorf("错误信息未指出文件缺失: %v", err)
	}
}
