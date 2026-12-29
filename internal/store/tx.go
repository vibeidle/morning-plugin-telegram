package store

import (
	"context"
	"database/sql"
)

type txContextKey struct{}
type readTxContextKey struct{}

type dbQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func txFromContext(ctx context.Context) *sql.Tx {
	if ctx == nil {
		return nil
	}
	tx, _ := ctx.Value(txContextKey{}).(*sql.Tx)
	return tx
}

func readTxFromContext(ctx context.Context) *sql.Tx {
	if ctx == nil {
		return nil
	}
	tx, _ := ctx.Value(readTxContextKey{}).(*sql.Tx)
	return tx
}

// r returns the active write transaction when inside WithTx, or the active read-snapshot transaction
// when inside WithReadTx, otherwise the read-only connection pool (readDB).
func (s *Store) r(ctx context.Context) dbQuerier {
	if tx := txFromContext(ctx); tx != nil {
		return tx
	}
	if tx := readTxFromContext(ctx); tx != nil {
		return tx
	}
	return s.readDB
}

// w returns the active write transaction when inside WithTx, otherwise the single-writer connection pool (writeDB).
func (s *Store) w(ctx context.Context) dbQuerier {
	if tx := txFromContext(ctx); tx != nil {
		return tx
	}
	return s.writeDB
}

// WithReadTx executes fn inside a single consistent WAL read-snapshot transaction on readDB
// without contending on writeDB (SPEC v3 §1.2.4 / M1). If ctx already carries an outer write
// or read transaction, fn joins it directly.
func (s *Store) WithReadTx(ctx context.Context, fn func(rCtx context.Context) error) error {
	if txFromContext(ctx) != nil || readTxFromContext(ctx) != nil {
		return fn(ctx)
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rCtx := context.WithValue(ctx, readTxContextKey{}, tx)
	return fn(rCtx)
}

// WithTx executes fn inside a single SQLite transaction. If ctx already carries a transaction
// from an outer WithTx call, fn joins that transaction directly without starting a nested one.
func (s *Store) WithTx(ctx context.Context, fn func(txCtx context.Context) error) error {
	if txFromContext(ctx) != nil {
		return fn(ctx)
	}
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	txCtx := context.WithValue(ctx, txContextKey{}, tx)
	if err := fn(txCtx); err != nil {
		return err
	}
	return tx.Commit()
}
