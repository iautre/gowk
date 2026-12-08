package gowk

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
)

const (
	TRANSACTION = "transaction"
)

type Transaction struct {
	Begin bool
	mu    sync.Mutex

	// Tx 保留给 PostgreSQL 老代码使用；pgTx / sqlTx 是实际按后端持有的事务句柄。
	Tx    pgx.Tx
	pgTx  pgx.Tx
	sqlTx *sql.Tx
}

func TransactionHandler() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		ctx.Set(TRANSACTION, &Transaction{})
		defer func() {
			if tx, ok := ctx.Value(TRANSACTION).(*Transaction); ok && tx != nil && tx.Begin && (tx.Tx != nil || tx.pgTx != nil || tx.sqlTx != nil) {
				if err := recover(); err != nil {
					Rollback(ctx)
					panic(err)
				} else if len(ctx.Errors) > 0 {
					Rollback(ctx)
				} else {
					Commit(ctx)
				}
			}
		}()
		ctx.Next()
	}
}

func Begin(ctx context.Context) error {
	v := ctx.Value(TRANSACTION)
	tx, ok := v.(*Transaction)
	if !ok || tx == nil {
		slog.InfoContext(ctx, "开启事务失败，未配置事务")
		return errors.New("开启事务失败，未配置事务 TransactionHandler")
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	tx.Begin = true
	return nil
}

func End(ctx context.Context, err error) {
	if err != nil {
		Rollback(ctx)
	} else {
		Commit(ctx)
	}
}

func Commit(ctx context.Context) {
	v := ctx.Value(TRANSACTION)
	tx, _ := v.(*Transaction)
	if tx == nil {
		return
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.Begin && (tx.Tx != nil || tx.pgTx != nil || tx.sqlTx != nil) {
		if tx.pgTx != nil {
			if err := tx.pgTx.Commit(ctx); err != nil {
				slog.ErrorContext(ctx, "事务提交失败", "err", err)
			}
		} else if tx.Tx != nil {
			if err := tx.Tx.Commit(ctx); err != nil {
				slog.ErrorContext(ctx, "事务提交失败", "err", err)
			}
		}
		if tx.sqlTx != nil {
			if err := tx.sqlTx.Commit(); err != nil {
				slog.ErrorContext(ctx, "事务提交失败", "err", err)
			}
		}
		tx.Begin = false
		tx.Tx = nil
		tx.pgTx = nil
		tx.sqlTx = nil
	}
}

func Rollback(ctx context.Context) {
	v := ctx.Value(TRANSACTION)
	tx, _ := v.(*Transaction)
	if tx == nil {
		return
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.Begin && (tx.Tx != nil || tx.pgTx != nil || tx.sqlTx != nil) {
		if tx.pgTx != nil {
			if err := tx.pgTx.Rollback(ctx); err != nil {
				slog.ErrorContext(ctx, "事务回滚失败", "err", err)
			}
		} else if tx.Tx != nil {
			if err := tx.Tx.Rollback(ctx); err != nil {
				slog.ErrorContext(ctx, "事务回滚失败", "err", err)
			}
		}
		if tx.sqlTx != nil {
			if err := tx.sqlTx.Rollback(); err != nil {
				slog.ErrorContext(ctx, "事务回滚失败", "err", err)
			}
		}
		tx.Begin = false
		tx.Tx = nil
		tx.pgTx = nil
		tx.sqlTx = nil
	}
}
