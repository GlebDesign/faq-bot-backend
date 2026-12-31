package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	if dsn == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, WrapError("DATABASE_URL is invalid", err)
	}
	cfg.ConnectTimeout = 5 * time.Second
	cfg.RuntimeParams["statement_timeout"] = "5000"
	cfg.RuntimeParams["idle_in_transaction_session_timeout"] = "5000"
	pool := stdlib.OpenDB(*cfg)
	pool.SetMaxOpenConns(25)
	pool.SetMaxIdleConns(10)
	pool.SetConnMaxLifetime(5 * time.Minute)
	pool.SetConnMaxIdleTime(time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.PingContext(pingCtx); err != nil {
		return nil, WrapError("PostgreSQL connection failed", errors.Join(err, pool.Close()))
	}
	return pool, nil
}

func WithTx(ctx context.Context, pool *sql.DB, fn func(context.Context, *sql.Tx) error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return WrapError("begin transaction", err)
	}
	defer func() {
		rollbackErr := tx.Rollback()
		if rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, WrapError("rollback transaction", rollbackErr))
		}
	}()
	if err := fn(ctx, tx); err != nil {
		return WrapError("transaction callback", err)
	}
	if err := tx.Commit(); err != nil {
		return WrapError("commit transaction", err)
	}
	return nil
}

func WithReadCommitted(ctx context.Context, pool *sql.DB, fn func(context.Context, *sql.Tx) error) error {
	return WithTx(ctx, pool, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return WrapError("set transaction isolation", err)
		}
		return fn(ctx, tx)
	})
}
