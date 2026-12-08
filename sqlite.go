package gowk

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	_ "modernc.org/sqlite"
)

// sqliteBusyTimeoutMS 是连接级忙等上限，用于兜住跨进程写冲突
// （同一文件被多个进程打开时，进程内排队管不到对端）。
const sqliteBusyTimeoutMS = 5000

// sqliteMaxReadConns 是读池连接数硬上限，防止误配成极大值耗尽文件描述符。
const sqliteMaxReadConns = 64

// sqliteDSN 把文件路径拼成 SQLite 可安全解析的 URI。
//
// 不能直接 fmt.Sprintf("file:%s?...", path)：驱动会把带 file: 前缀的 DSN 交给
// SQLite 原生 URI 解析，路径里的 '#' 会被当成 fragment 丢弃、'?' 会被当成参数起点，
// 于是数据库被静默建到别的文件名上。这里转绝对路径再做 percent 转义。
//
// txlock 非空时写入 _txlock（写连接用 "immediate"），让事务在 BEGIN 阶段就拿写锁，
// 避免"读事务升级写锁"那种无法安全重试的 SQLITE_BUSY。
//
// readOnly 为 true 时追加 _pragma=query_only(1)，把读池变成硬只读：
// 任何写语句误投到读池会立即报错，而不是悄悄和写队列抢文件锁。
func sqliteDSN(path, txlock string, readOnly bool) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("解析 SQLITE_PATH %q 失败: %w", path, err)
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", sqliteBusyTimeoutMS))
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	// query_only 必须放在最后：前面的 pragma 里 journal_mode 需要写权限。
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	}
	if txlock != "" {
		q.Set("_txlock", txlock)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// sqliteIsReadOnly 判断一条语句能否安全地走读池。
//
// 不能按"Query/QueryRow 就是读"来判断：INSERT/UPDATE/DELETE ... RETURNING 同样返回结果集，
// sqlc 的 :one 就会把它生成为 QueryRow。这里只把确定的只读语句放行：
//   - SELECT / EXPLAIN / VALUES 开头；
//   - WITH 开头且正文里没有写关键字（CTE 里可能藏 INSERT/UPDATE/DELETE）。
//
// 其余一律走写连接：判断不准时宁可牺牲一点读并发，也不能让写绕过写队列。
func sqliteIsReadOnly(query string) bool {
	kw, rest := sqliteLeadingKeyword(query)
	switch kw {
	case "select", "explain", "values":
		return true
	case "with":
		return !sqliteHasWriteKeyword(rest)
	default:
		return false
	}
}

// sqliteLeadingKeyword 跳过空白与行/块注释，返回首个关键字（小写）及其后的剩余内容。
func sqliteLeadingKeyword(query string) (string, string) {
	i := 0
	for i < len(query) {
		c := query[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '(':
			i++
		case c == '-' && i+1 < len(query) && query[i+1] == '-':
			for i < len(query) && query[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			i += 2
			for i+1 < len(query) && !(query[i] == '*' && query[i+1] == '/') {
				i++
			}
			i += 2
		default:
			start := i
			for i < len(query) && sqliteIsIdentByte(query[i]) {
				i++
			}
			return strings.ToLower(query[start:i]), query[i:]
		}
	}
	return "", ""
}

func sqliteIsIdentByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

// sqliteHasWriteKeyword 按单词边界检测写关键字，避免把 last_updated 之类的标识符当成 update。
func sqliteHasWriteKeyword(s string) bool {
	lower := strings.ToLower(s)
	for _, kw := range [...]string{"insert", "update", "delete", "replace", "returning"} {
		for i := 0; ; {
			j := strings.Index(lower[i:], kw)
			if j < 0 {
				break
			}
			j += i
			end := j + len(kw)
			leftOK := j == 0 || !sqliteIsIdentByte(lower[j-1])
			rightOK := end == len(lower) || !sqliteIsIdentByte(lower[end])
			if leftOK && rightOK {
				return true
			}
			i = end
		}
	}
	return false
}

var (
	// defaultSQLiteWrite 是单连接的写句柄：所有 Exec 与显式事务都走它，
	// 写操作因此在进程内严格排队，不依赖 busy_timeout 硬等。
	defaultSQLiteWrite atomic.Pointer[sql.DB]
	// defaultSQLiteRead 是多连接的读池：WAL 下读不被写阻塞，可真正并发。
	defaultSQLiteRead atomic.Pointer[sql.DB]
	sqliteInitOnce    sync.Once
	sqliteInitErr     error
)

// initSQLite 打开读、写两个句柄。使用纯 Go 驱动，避免 Alpine 镜像里的 cgo 依赖。
//
// SQLite 本身只有单写者，这里把并发模型做在连接层：
//   - 写句柄 MaxOpenConns=1 + _txlock=immediate：写与事务串行，不会出现 database is locked；
//   - 读池 MaxOpenConns=sqliteReadConns：读与写互不阻塞（WAL），并发跟随连接数。
func initSQLite() error {
	if dbDriver != DBKindSQLite {
		return nil
	}
	if sqlitePath == "" {
		return fmt.Errorf("DATABASE_DRIVER=sqlite 但 SQLITE_PATH 为空")
	}
	if dir := filepath.Dir(sqlitePath); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建 SQLite 目录 %q 失败: %w", dir, err)
		}
	}
	writeDSN, err := sqliteDSN(sqlitePath, "immediate", false)
	if err != nil {
		return err
	}
	readDSN, err := sqliteDSN(sqlitePath, "", true)
	if err != nil {
		return err
	}

	// 先写后读：第一个连接负责把 journal_mode 切到 WAL 并落盘。
	write, err := openSQLite("write", writeDSN, 1)
	if err != nil {
		return err
	}
	readConns := sqliteReadConns
	if readConns > sqliteMaxReadConns {
		slog.Warn("SQLITE_READ_CONNS 过大，已收敛到上限", "configured", sqliteReadConns, "max", sqliteMaxReadConns)
		readConns = sqliteMaxReadConns
	}
	read, err := openSQLite("read", readDSN, readConns)
	if err != nil {
		_ = write.Close()
		return err
	}
	defaultSQLiteWrite.Store(write)
	defaultSQLiteRead.Store(read)
	slog.Info("SQLite 连接成功", "path", sqlitePath, "read_conns", readConns)
	return nil
}

// openSQLite 打开一个句柄并 Ping 验证可用。
func openSQLite(label, dsn string, maxConns int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite（%s）失败: %w", label, err)
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	ctx, cancel := context.WithTimeout(context.Background(), migrationConnectTimeout)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接 SQLite（%s）失败: %w", label, err)
	}
	return db, nil
}

// InitSQLite 触发 SQLite 的 sync.Once 初始化。
func InitSQLite() error {
	sqliteInitOnce.Do(func() { sqliteInitErr = initSQLite() })
	return sqliteInitErr
}

// SQLite 返回写句柄（单连接）：Exec、显式事务、DDL 都应走它。
// 非 SQLite 模式或初始化失败时返回 nil；只读查询请用 SQLiteRead。
func SQLite(ctx context.Context) *sql.DB {
	sqliteInitOnce.Do(func() { sqliteInitErr = initSQLite() })
	return defaultSQLiteWrite.Load()
}

// SQLiteRead 返回读池（多连接）。仅供只读查询使用：
// 在该句柄上执行写语句不会被进程内的写队列串行化，写请走 SQLite(ctx) 或 Querier(ctx)。
func SQLiteRead(ctx context.Context) *sql.DB {
	sqliteInitOnce.Do(func() { sqliteInitErr = initSQLite() })
	return defaultSQLiteRead.Load()
}

// sqliteReady 报告读、写两个句柄是否都已就绪。
func sqliteReady() bool {
	return defaultSQLiteWrite.Load() != nil && defaultSQLiteRead.Load() != nil
}

func closeSQLite() {
	if db := defaultSQLiteRead.Load(); db != nil {
		_ = db.Close()
	}
	if db := defaultSQLiteWrite.Load(); db != nil {
		_ = db.Close()
	}
}
