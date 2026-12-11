package gowk

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationsTable 记录已应用的迁移版本。
const migrationsTable = "gowk_schema_migrations"

// migrationLockKey 是 pg_advisory_lock 的固定 key，保证多实例并发启动时迁移串行执行。
const migrationLockKey int64 = 1734023551

// migrationSource 是一个迁移来源：fsys 中 dir 目录下的 NNNN_name.sql 文件集合。
// 业务方通过 AddMigrations 注册（通常是 embed.FS）。
type migrationSource struct {
	fsys fs.FS
	dir  string
}

var (
	migrationSources       []migrationSource
	sqliteMigrationSources []migrationSource
)

// AddMigrations 注册一个迁移来源。fsys 通常是业务项目用 //go:embed 嵌入的 embed.FS，
// dir 是其中存放 NNNN_name.sql 的目录（embed 当前目录传 "."）。
//
// 文件名格式：版本号在前、下划线、描述，扩展名 .sql，例如 0001_baseline.sql、0002_add_avatar.sql。
// 版本号按数值升序执行；版本号在所有来源内必须唯一。
//
// 注册后：gowk.Run 启动时会在连接 DB 成功后、对外提供服务前自动执行未应用的迁移，
// 失败则进程退出（fail-fast）。未调用 AddMigrations 的服务不执行迁移。
func AddMigrations(fsys fs.FS, dir string) {
	migrationSources = append(migrationSources, migrationSource{fsys: fsys, dir: dir})
}

// AddSQLiteMigrations 注册 SQLite 迁移来源，用法与 AddMigrations 一致。
func AddSQLiteMigrations(fsys fs.FS, dir string) {
	sqliteMigrationSources = append(sqliteMigrationSources, migrationSource{fsys: fsys, dir: dir})
}

// hasMigrations 报告是否注册过迁移来源。
func hasMigrations() bool {
	return len(migrationSources) > 0 || len(sqliteMigrationSources) > 0
}

func hasMigrationsFor(kind DBKind) bool {
	if kind == DBKindSQLite {
		return len(sqliteMigrationSources) > 0
	}
	return len(migrationSources) > 0
}

type migration struct {
	version  int64
	name     string
	sql      string
	checksum string // SQL 内容的 sha256 十六进制，用于检测已应用文件是否被改动
}

func loadMigrations() ([]migration, error) {
	return loadMigrationsFrom(migrationSources)
}

func loadSQLiteMigrations() ([]migration, error) {
	return loadMigrationsFrom(sqliteMigrationSources)
}

// loadMigrationsFrom 读取给定来源里的迁移文件，按版本号升序返回，版本号重复时报错。
func loadMigrationsFrom(sources []migrationSource) ([]migration, error) {
	var all []migration
	seen := make(map[int64]string)
	for _, src := range sources {
		entries, err := fs.ReadDir(src.fsys, src.dir)
		if err != nil {
			return nil, fmt.Errorf("read migrations dir %q: %w", src.dir, err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
				continue
			}
			version, name, err := parseMigrationName(e.Name())
			if err != nil {
				return nil, err
			}
			if prev, ok := seen[version]; ok {
				return nil, fmt.Errorf("duplicate migration version %d: %q and %q", version, prev, e.Name())
			}
			seen[version] = e.Name()
			path := e.Name()
			if src.dir != "" && src.dir != "." {
				path = src.dir + "/" + e.Name()
			}
			content, err := fs.ReadFile(src.fsys, path)
			if err != nil {
				return nil, fmt.Errorf("read migration %q: %w", e.Name(), err)
			}
			all = append(all, migration{
				version:  version,
				name:     name,
				sql:      string(content),
				checksum: fmt.Sprintf("%x", sha256.Sum256(content)),
			})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].version < all[j].version })
	return all, nil
}

// parseMigrationName 从 NNNN_name.sql 解析版本号与描述。描述允许为空（如 0001.sql）。
func parseMigrationName(filename string) (int64, string, error) {
	base := strings.TrimSuffix(filename, ".sql")
	numStr := base
	name := ""
	if before, after, ok := strings.Cut(base, "_"); ok {
		numStr = before
		name = after
	}
	v, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("invalid migration filename %q (expect NNNN_name.sql): %w", filename, err)
	}
	if v <= 0 {
		return 0, "", fmt.Errorf("invalid migration version in %q: version must be > 0", filename)
	}
	return v, name, nil
}

// runMigrations 按当前驱动执行迁移：PostgreSQL 走 advisory lock + 独立连接，
// SQLite 走 BEGIN IMMEDIATE。对应驱动没有注册迁移来源时直接返回 nil。
func runMigrations(ctx context.Context) error {
	switch DBKind(dbDriver) {
	case DBKindPostgres:
		return runPostgresMigrations(ctx)
	case DBKindSQLite:
		return runSQLiteMigrations(ctx)
	case DBKindNone:
		if hasMigrations() {
			return errors.New("migrations registered but database is disabled (DATABASE_ENABLED=false or DATABASE_DRIVER=none)")
		}
		return nil
	default:
		return fmt.Errorf("invalid DATABASE_DRIVER=%q", dbDriver)
	}
}

func runPostgresMigrations(ctx context.Context) error {
	if !hasMigrationsFor(DBKindPostgres) {
		// 只注册了 SQLite 迁移却跑在 postgres 上时，迁移会被静默跳过，表结构不会创建。
		if len(sqliteMigrationSources) > 0 {
			slog.Warn("当前驱动为 postgres，但只注册了 SQLite 迁移（AddSQLiteMigrations），未执行任何迁移")
		}
		return nil
	}
	if databaseDsn == "" {
		return errors.New("migrations registered but DATABASE_DSN is empty")
	}
	migs, err := loadMigrations()
	if err != nil {
		return err
	}
	if len(migs) == 0 {
		return nil
	}

	conn, err := connectForMigration(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", migrationLockKey); err != nil {
			slog.Warn("释放迁移锁失败", "err", err)
		}
	}()

	if _, err := conn.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+migrationsTable+
		" (version bigint PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now(), checksum text)"); err != nil {
		return fmt.Errorf("create migrations table: %w", err)
	}
	// 老库建表时没有 checksum 列，补上；IF NOT EXISTS 保证幂等。
	if _, err := conn.Exec(ctx, "ALTER TABLE "+migrationsTable+" ADD COLUMN IF NOT EXISTS checksum text"); err != nil {
		return fmt.Errorf("add checksum column to migrations table: %w", err)
	}

	applied, err := loadAppliedVersions(ctx, conn)
	if err != nil {
		return err
	}
	checksums, err := loadAppliedChecksums(ctx, conn)
	if err != nil {
		return err
	}
	if err := verifyNoMissingFiles(migs, applied); err != nil {
		return err
	}
	backfill, err := verifyAppliedChecksums(migs, applied, checksums)
	if err != nil {
		return err
	}
	// 存量记录补写 checksum，作为此后一致性校验的基准。
	for version, checksum := range backfill {
		if _, err := conn.Exec(ctx,
			"UPDATE "+migrationsTable+" SET checksum = $1 WHERE version = $2", checksum, version); err != nil {
			return fmt.Errorf("回填迁移 checksum %04d: %w", version, err)
		}
	}

	pending := 0
	for _, m := range migs {
		if applied[m.version] {
			continue
		}
		if err := applyMigration(ctx, conn, m); err != nil {
			return fmt.Errorf("apply migration %04d_%s: %w", m.version, m.name, err)
		}
		pending++
		slog.Info("迁移已应用", "version", m.version, "name", m.name)
	}
	if pending == 0 {
		slog.Info("数据库迁移：无待应用项", "total", len(migs))
	} else {
		slog.Info("数据库迁移完成", "applied", pending, "total", len(migs))
	}
	return nil
}

// runSQLiteMigrations 使用 BEGIN IMMEDIATE 串行执行 SQLite 迁移。
// 迁移来源由 AddSQLiteMigrations 单独注册，PG 来源不会被误用。
func runSQLiteMigrations(ctx context.Context) error {
	if !hasMigrationsFor(DBKindSQLite) {
		// 只注册了 PostgreSQL 迁移却跑在 sqlite 上时，迁移会被静默跳过，表结构不会创建。
		if len(migrationSources) > 0 {
			slog.Warn("当前驱动为 sqlite，但只注册了 PostgreSQL 迁移（AddMigrations），未执行任何迁移；请改用 AddSQLiteMigrations")
		}
		return nil
	}
	migs, err := loadSQLiteMigrations()
	if err != nil {
		return err
	}
	if len(migs) == 0 {
		return nil
	}
	db := SQLite(ctx)
	if db == nil {
		return errors.New("sqlite unavailable for migrations")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin sqlite migration: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
				slog.Warn("SQLite 迁移回滚失败", "err", err)
			}
		}
	}()

	if _, err := conn.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+migrationsTable+
		" (version INTEGER PRIMARY KEY, name TEXT NOT NULL, checksum TEXT, applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')))"); err != nil {
		return fmt.Errorf("create sqlite migrations table: %w", err)
	}
	// SQLite 不支持 ADD COLUMN IF NOT EXISTS，先探测列是否已存在。
	hasChecksum, err := sqliteMigrationHasChecksum(ctx, conn)
	if err != nil {
		return err
	}
	if !hasChecksum {
		if _, err := conn.ExecContext(ctx, "ALTER TABLE "+migrationsTable+" ADD COLUMN checksum TEXT"); err != nil {
			return fmt.Errorf("add checksum column to sqlite migrations table: %w", err)
		}
	}
	applied, err := loadSQLiteAppliedVersions(ctx, conn)
	if err != nil {
		return err
	}
	checksums, err := loadSQLiteAppliedChecksums(ctx, conn)
	if err != nil {
		return err
	}
	if err := verifyNoMissingFiles(migs, applied); err != nil {
		return err
	}
	backfill, err := verifyAppliedChecksums(migs, applied, checksums)
	if err != nil {
		return err
	}
	for version, checksum := range backfill {
		if _, err := conn.ExecContext(ctx,
			"UPDATE "+migrationsTable+" SET checksum = ? WHERE version = ?", checksum, version); err != nil {
			return fmt.Errorf("回填 sqlite 迁移 checksum %04d: %w", version, err)
		}
	}

	pending := 0
	for _, m := range migs {
		if applied[m.version] {
			continue
		}
		if _, err := conn.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("apply sqlite migration %04d_%s: %w", m.version, m.name, err)
		}
		if _, err := conn.ExecContext(ctx,
			"INSERT INTO "+migrationsTable+" (version, name, checksum) VALUES (?, ?, ?)", m.version, m.name, m.checksum); err != nil {
			return err
		}
		pending++
		slog.Info("SQLite 迁移已应用", "version", m.version, "name", m.name)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit sqlite migration: %w", err)
	}
	committed = true
	if pending == 0 {
		slog.Info("SQLite 迁移：无待应用项", "total", len(migs))
	} else {
		slog.Info("SQLite 迁移完成", "applied", pending, "total", len(migs))
	}
	return nil
}

func loadSQLiteAppliedVersions(ctx context.Context, conn *sql.Conn) (map[int64]bool, error) {
	rows, err := conn.QueryContext(ctx, "SELECT version FROM "+migrationsTable)
	if err != nil {
		return nil, fmt.Errorf("query applied sqlite migrations: %w", err)
	}
	defer rows.Close()
	applied := make(map[int64]bool)
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

// migrationQuerier 是 *sql.Conn 与 *sql.DB 共有的查询能力，便于迁移主流程与
// migrate-status 复用同一套 checksum 读取逻辑。
type migrationQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// sqliteMigrationHasChecksum 探测迁移表是否已有 checksum 列。
func sqliteMigrationHasChecksum(ctx context.Context, conn migrationQuerier) (bool, error) {
	rows, err := conn.QueryContext(ctx, "PRAGMA table_info("+migrationsTable+")")
	if err != nil {
		return false, fmt.Errorf("inspect sqlite migrations table: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == "checksum" {
			return true, nil
		}
	}
	return false, rows.Err()
}

// loadSQLiteAppliedChecksums 读取 SQLite 迁移记录的 checksum，空串表示存量未登记。
func loadSQLiteAppliedChecksums(ctx context.Context, conn migrationQuerier) (map[int64]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT version, COALESCE(checksum, '') FROM "+migrationsTable)
	if err != nil {
		return nil, fmt.Errorf("query applied sqlite migration checksums: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var v int64
		var cs string
		if err := rows.Scan(&v, &cs); err != nil {
			return nil, err
		}
		out[v] = cs
	}
	return out, rows.Err()
}

// applyMigration 在单个事务里执行迁移 SQL 并记录版本，任一步失败回滚。
func applyMigration(ctx context.Context, conn *pgx.Conn, m migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, m.sql); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		"INSERT INTO "+migrationsTable+" (version, name, checksum) VALUES ($1, $2, $3)", m.version, m.name, m.checksum); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// loadAppliedVersions 读取已应用的版本集合。
func loadAppliedVersions(ctx context.Context, conn *pgx.Conn) (map[int64]bool, error) {
	rows, err := conn.Query(ctx, "SELECT version FROM "+migrationsTable)
	if err != nil {
		return nil, fmt.Errorf("query applied migrations: %w", err)
	}
	defer rows.Close()
	applied := make(map[int64]bool)
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

// verifyNoMissingFiles 检测"库里已应用、但磁盘上找不到对应文件"的迁移。
// 这类情况通常是有人删除了已发布的迁移文件，会让新旧环境的表结构分叉，故 fail-fast。
func verifyNoMissingFiles(migs []migration, applied map[int64]bool) error {
	for version := range applied {
		found := false
		for _, m := range migs {
			if m.version == version {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("迁移 %04d 已应用在库中，但磁盘上找不到对应的迁移文件；"+
				"已发布的迁移文件不可删除，请恢复该文件", version)
		}
	}
	return nil
}

// verifyAppliedChecksums 对照磁盘迁移文件校验已应用记录。
// 规则：
//   - 记录 checksum 为空（存量升级）→ 回填当前文件 checksum，不报错；
//   - 记录 checksum 与文件一致 → 跳过；
//   - 不一致 → 报错（文件被改动）。
//
// 返回需要回填的 version -> checksum 映射；内容不一致时返回错误（fail-fast）。
func verifyAppliedChecksums(migs []migration, applied map[int64]bool, checksums map[int64]string) (map[int64]string, error) {
	backfill := make(map[int64]string)
	for _, m := range migs {
		if !applied[m.version] {
			continue
		}
		stored := checksums[m.version]
		switch {
		case stored == "":
			// 存量记录（升级前写入，无 checksum）：信任当前文件，回填作为基准。
			backfill[m.version] = m.checksum
		case stored != m.checksum:
			return nil, fmt.Errorf("迁移 %04d_%s.sql 内容已被修改（已应用的迁移不可改动）；"+
				"库中 checksum=%s，当前文件=%s。请新增更高版本号的迁移，不要改动已发布文件",
				m.version, m.name, stored[:min(12, len(stored))], m.checksum[:min(12, len(m.checksum))])
		}
	}
	return backfill, nil
}

// loadAppliedChecksums 读取已应用迁移记录的 checksum。
// value 为空串表示存量记录（升级前写入，当时还没有 checksum 列）——
// 首次校验时回填当前文件内容作为基准，之后才做一致性比对。
func loadAppliedChecksums(ctx context.Context, conn *pgx.Conn) (map[int64]string, error) {
	rows, err := conn.Query(ctx, "SELECT version, COALESCE(checksum, '') FROM "+migrationsTable)
	if err != nil {
		return nil, fmt.Errorf("query applied migration checksums: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var v int64
		var cs string
		if err := rows.Scan(&v, &cs); err != nil {
			return nil, err
		}
		out[v] = cs
	}
	return out, rows.Err()
}

// connectForMigration 建立用于迁移的独立连接，在 migrationConnectTimeout 内带重试，连不上则返回错误。
//
// 用 pgxpool.ParseConfig 解析 DSN（与 gowk 主连接池一致），它能识别并剥离 pool_max_conns 等
// pgxpool 专属参数；取其 ConnConfig 建单连接。若直接用 pgx.Connect(dsn)，pool_* 参数会被当作
// PG 服务器配置发送，触发 FATAL: unrecognized configuration parameter。
func connectForMigration(ctx context.Context) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, migrationConnectTimeout)
	defer cancel()

	poolCfg, err := pgxpool.ParseConfig(databaseDsn)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_DSN for migration: %w", err)
	}
	connCfg := poolCfg.ConnConfig

	var lastErr error
	for {
		conn, err := pgx.ConnectConfig(ctx, connCfg)
		if err == nil {
			if perr := conn.Ping(ctx); perr == nil {
				return conn, nil
			} else {
				lastErr = perr
				conn.Close(ctx)
			}
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connect for migration: %w (last error: %v)", ctx.Err(), lastErr)
		case <-time.After(pgRetryBaseInterval):
		}
	}
}

// migrationStatus 打印各迁移的应用状态，供 `server migrate-status` 子命令使用。返回退出码。
func migrationStatus(ctx context.Context) int {
	if !hasMigrations() {
		slog.Info("未注册任何迁移来源")
		return 0
	}
	if DBKind(dbDriver) == DBKindSQLite {
		return sqliteMigrationStatus(ctx)
	}
	if DBKind(dbDriver) != DBKindPostgres || databaseDsn == "" {
		slog.Error("当前驱动不是 postgres 或 DATABASE_DSN 为空，无法查询迁移状态", "driver", dbDriver)
		return 1
	}
	migs, err := loadMigrations()
	if err != nil {
		slog.Error("加载迁移失败", "err", err)
		return 1
	}
	conn, err := connectForMigration(ctx)
	if err != nil {
		slog.Error("连接数据库失败", "err", err)
		return 1
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+migrationsTable+
		" (version bigint PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now(), checksum text)"); err != nil {
		slog.Error("创建迁移表失败", "err", err)
		return 1
	}
	if _, err := conn.Exec(ctx, "ALTER TABLE "+migrationsTable+" ADD COLUMN IF NOT EXISTS checksum text"); err != nil {
		slog.Error("补充 checksum 列失败", "err", err)
		return 1
	}
	applied, err := loadAppliedVersions(ctx, conn)
	if err != nil {
		slog.Error("读取已应用版本失败", "err", err)
		return 1
	}
	checksums, err := loadAppliedChecksums(ctx, conn)
	if err != nil {
		slog.Error("读取迁移 checksum 失败", "err", err)
		return 1
	}
	printMigrationStatus(migs, applied, checksums)
	return 0
}

func sqliteMigrationStatus(ctx context.Context) int {
	if !hasMigrationsFor(DBKindSQLite) {
		slog.Info("未注册 SQLite 迁移来源")
		return 0
	}
	migs, err := loadSQLiteMigrations()
	if err != nil {
		slog.Error("加载 SQLite 迁移失败", "err", err)
		return 1
	}
	db := SQLite(ctx)
	if db == nil {
		slog.Error("SQLite 不可用，无法查询迁移状态")
		return 1
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+migrationsTable+
		" (version INTEGER PRIMARY KEY, name TEXT NOT NULL, checksum TEXT, applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')))"); err != nil {
		slog.Error("创建 SQLite 迁移表失败", "err", err)
		return 1
	}
	hasChecksum, err := sqliteMigrationHasChecksum(ctx, db)
	if err != nil {
		slog.Error("探测 SQLite 迁移表 checksum 列失败", "err", err)
		return 1
	}
	if !hasChecksum {
		if _, err := db.ExecContext(ctx, "ALTER TABLE "+migrationsTable+" ADD COLUMN checksum TEXT"); err != nil {
			slog.Error("补充 SQLite checksum 列失败", "err", err)
			return 1
		}
	}
	applied, err := loadSQLiteAppliedVersionsFromDB(ctx, db)
	if err != nil {
		slog.Error("读取 SQLite 已应用版本失败", "err", err)
		return 1
	}
	checksums, err := loadSQLiteAppliedChecksums(ctx, db)
	if err != nil {
		slog.Error("读取 SQLite 迁移 checksum 失败", "err", err)
		return 1
	}
	printMigrationStatus(migs, applied, checksums)
	return 0
}

func loadSQLiteAppliedVersionsFromDB(ctx context.Context, db *sql.DB) (map[int64]bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT version FROM "+migrationsTable)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	applied := make(map[int64]bool)
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

func printMigrationStatus(migs []migration, applied map[int64]bool, checksums map[int64]string) {
	for _, m := range migs {
		state := "pending"
		if applied[m.version] {
			state = "applied"
			// 三态：match=内容与记录一致；mismatch=文件被改动；unknown=存量记录尚未登记 checksum。
			stored := checksums[m.version]
			switch {
			case stored == "":
				state = "applied/unknown"
			case stored != m.checksum:
				state = "applied/MISMATCH"
			}
		}
		slog.Info("迁移状态", "version", m.version, "name", m.name, "state", state)
	}
}
