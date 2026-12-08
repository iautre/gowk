package gowk

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type DBKind string

const (
	DBKindPostgres DBKind = "postgres"
	DBKindSQLite   DBKind = "sqlite"
	DBKindNone     DBKind = "none"
)

// DBResult 抽象 pgconn.CommandTag 与 sql.Result 的公共能力。
type DBResult interface {
	RowsAffected() int64
}

// DBRows 抽象 pgx.Rows 与 sql.Rows 的公共能力。
type DBRows interface {
	Next() bool
	Scan(dest ...any) error
	Close()
	Err() error
}

// DBRow 抽象 pgx.Row 与 sql.Row 的公共能力。
type DBRow interface {
	Scan(dest ...any) error
}

// DBQuerier 是双后端共用的最小查询接口。
//
// 方法名沿用 database/sql 的含义，不表示"读"：
//   - Exec 用于不取回结果集的语句（DDL、无 RETURNING 的 DML）；
//   - Query / QueryRow 用于任何返回结果集的语句，包括 INSERT/UPDATE/DELETE ... RETURNING。
//
// SQLite 后端会按语句本身判断走读池还是写连接（见 sqliteIsReadOnly），
// 所以调用方**不需要**手工区分读写，也**不要**为了"它是写"而强行改用 Exec ——
// 那会让 RETURNING 的结果失去接收方。
type DBQuerier interface {
	Exec(ctx context.Context, query string, args ...any) (DBResult, error)
	Query(ctx context.Context, query string, args ...any) (DBRows, error)
	QueryRow(ctx context.Context, query string, args ...any) DBRow
}

// DBTx 在 DBQuerier 之上增加事务控制。
type DBTx interface {
	DBQuerier
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// DBHandle 代表一个数据库后端实例。
// 刻意不提供 Close：句柄是进程级单例，随进程退出由关闭逻辑统一释放，
// 若暴露 Close，任何一处 defer h.Close() 都会关掉全局连接池。
type DBHandle interface {
	Kind() DBKind
	DBQuerier
	Ping(ctx context.Context) error
	Begin(ctx context.Context) (DBTx, error)
}

// DB 保留原签名，返回 PostgreSQL 连接池，兼容现有 auth / console 代码。
// 注意：SQLite 模式下该函数返回 nil；新代码应使用 Handle(ctx) / Querier(ctx)。
func DB(ctx context.Context) *pgxpool.Pool {
	return Postgres(ctx)
}

// Handle 按配置返回统一数据库句柄；无数据库或未启用时返回 nil。
func Handle(ctx context.Context) DBHandle {
	switch dbDriver {
	case DBKindPostgres:
		pool := Postgres(ctx)
		if pool == nil {
			return nil
		}
		return pgHandle{pool: pool}
	case DBKindSQLite:
		write, read := SQLite(ctx), SQLiteRead(ctx)
		if write == nil || read == nil {
			return nil
		}
		return sqlHandle{write: write, read: read}
	default:
		return nil
	}
}

// Querier 返回当前上下文中的事务（若已开启），否则返回数据库句柄。
//
// 业务代码统一用这个入口执行 SQL，不必知道后端是 PG 还是 SQLite：
//   - 上下文里有事务 → 事务连接，读写都落在同一事务内；
//   - PostgreSQL → 连接池；
//   - SQLite → 写连接负责 Exec 与事务，读池负责只读查询，按语句自动路由。
//
// 因此业务侧照常写 "INSERT ... RETURNING" 走 QueryRow 即可，不需要为 SQLite 单独改写。
func Querier(ctx context.Context) (DBQuerier, error) {
	if tx, ok := ctx.Value(TRANSACTION).(*Transaction); ok && tx != nil {
		q, err := tx.querier(ctx)
		if err != nil {
			return nil, err
		}
		if q != nil {
			return q, nil
		}
	}
	h := Handle(ctx)
	if h == nil {
		return nil, errors.New("database unavailable")
	}
	return h, nil
}

func (t *Transaction) querier(ctx context.Context) (DBQuerier, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.Begin {
		return nil, nil
	}
	if t.pgTx != nil {
		return pgTxAdapter{tx: t.pgTx}, nil
	}
	if t.sqlTx != nil {
		return sqlTxAdapter{tx: t.sqlTx}, nil
	}
	if t.Tx != nil {
		return pgTxAdapter{tx: t.Tx}, nil
	}
	switch dbDriver {
	case DBKindPostgres:
		pool := Postgres(ctx)
		if pool == nil {
			return nil, errors.New("postgres unavailable")
		}
		pgTx, err := pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		t.pgTx = pgTx
		return pgTxAdapter{tx: pgTx}, nil
	case DBKindSQLite:
		db := SQLite(ctx)
		if db == nil {
			return nil, errors.New("sqlite unavailable")
		}
		sqlTx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		t.sqlTx = sqlTx
		return sqlTxAdapter{tx: sqlTx}, nil
	default:
		return nil, errors.New("database unavailable")
	}
}

// ---------- PostgreSQL 适配 ----------

type pgHandle struct{ pool *pgxpool.Pool }

func (h pgHandle) Kind() DBKind { return DBKindPostgres }

func (h pgHandle) Ping(ctx context.Context) error { return h.pool.Ping(ctx) }

func (h pgHandle) Begin(ctx context.Context) (DBTx, error) {
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return pgTxAdapter{tx: tx}, nil
}

func (h pgHandle) Exec(ctx context.Context, query string, args ...any) (DBResult, error) {
	tag, err := h.pool.Exec(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgResult{tag: tag}, nil
}

func (h pgHandle) Query(ctx context.Context, query string, args ...any) (DBRows, error) {
	return h.pool.Query(ctx, query, args...)
}

func (h pgHandle) QueryRow(ctx context.Context, query string, args ...any) DBRow {
	return h.pool.QueryRow(ctx, query, args...)
}

type pgTxAdapter struct{ tx pgx.Tx }

func (t pgTxAdapter) Exec(ctx context.Context, query string, args ...any) (DBResult, error) {
	tag, err := t.tx.Exec(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgResult{tag: tag}, nil
}

func (t pgTxAdapter) Query(ctx context.Context, query string, args ...any) (DBRows, error) {
	return t.tx.Query(ctx, query, args...)
}

func (t pgTxAdapter) QueryRow(ctx context.Context, query string, args ...any) DBRow {
	return t.tx.QueryRow(ctx, query, args...)
}

func (t pgTxAdapter) Commit(ctx context.Context) error   { return t.tx.Commit(ctx) }
func (t pgTxAdapter) Rollback(ctx context.Context) error { return t.tx.Rollback(ctx) }

type pgResult struct{ tag pgconn.CommandTag }

func (r pgResult) RowsAffected() int64 { return r.tag.RowsAffected() }

// ---------- SQLite 适配 ----------

// sqlHandle 把 SQLite 的读写句柄组合成一个 DBQuerier：
// Exec 与事务走单连接写句柄（进程内串行）；Query / QueryRow 按语句类型分流——
// 只读语句走多连接读池（WAL 下并发），带写语义的语句（如 INSERT ... RETURNING）走写句柄。
type sqlHandle struct {
	write *sql.DB
	read  *sql.DB
}

func (h sqlHandle) Kind() DBKind { return DBKindSQLite }

func (h sqlHandle) Ping(ctx context.Context) error {
	if err := h.write.PingContext(ctx); err != nil {
		return err
	}
	return h.read.PingContext(ctx)
}

func (h sqlHandle) Begin(ctx context.Context) (DBTx, error) {
	tx, err := h.write.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return sqlTxAdapter{tx: tx}, nil
}

func (h sqlHandle) Exec(ctx context.Context, query string, args ...any) (DBResult, error) {
	res, err := h.write.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return sqlResult{res: res}, nil
}

func (h sqlHandle) Query(ctx context.Context, query string, args ...any) (DBRows, error) {
	rows, err := h.queryDB(query).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return sqlRows{rows: rows}, nil
}

func (h sqlHandle) QueryRow(ctx context.Context, query string, args ...any) DBRow {
	return h.queryDB(query).QueryRowContext(ctx, query, args...)
}

// queryDB 决定一条返回结果集的语句走读池还是写连接。
// INSERT/UPDATE/DELETE ... RETURNING 也返回结果集，但它是写，必须走写连接排他的那一侧。
func (h sqlHandle) queryDB(query string) *sql.DB {
	if sqliteIsReadOnly(query) {
		return h.read
	}
	return h.write
}

type sqlTxAdapter struct{ tx *sql.Tx }

func (t sqlTxAdapter) Exec(ctx context.Context, query string, args ...any) (DBResult, error) {
	res, err := t.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return sqlResult{res: res}, nil
}

func (t sqlTxAdapter) Query(ctx context.Context, query string, args ...any) (DBRows, error) {
	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return sqlRows{rows: rows}, nil
}

func (t sqlTxAdapter) QueryRow(ctx context.Context, query string, args ...any) DBRow {
	return t.tx.QueryRowContext(ctx, query, args...)
}

func (t sqlTxAdapter) Commit(context.Context) error   { return t.tx.Commit() }
func (t sqlTxAdapter) Rollback(context.Context) error { return t.tx.Rollback() }

type sqlResult struct{ res sql.Result }

func (r sqlResult) RowsAffected() int64 {
	n, _ := r.res.RowsAffected()
	return n
}

type sqlRows struct{ rows *sql.Rows }

func (r sqlRows) Next() bool             { return r.rows.Next() }
func (r sqlRows) Scan(dest ...any) error { return r.rows.Scan(dest...) }
func (r sqlRows) Close()                 { _ = r.rows.Close() }
func (r sqlRows) Err() error             { return r.rows.Err() }

var (
	_ DBHandle = pgHandle{}
	_ DBHandle = sqlHandle{}
	_ DBTx     = pgTxAdapter{}
	_ DBTx     = sqlTxAdapter{}
	_ DBResult = pgResult{}
	_ DBResult = sqlResult{}
	_ DBRows   = sqlRows{}
)
