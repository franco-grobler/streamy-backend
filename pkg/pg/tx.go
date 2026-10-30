package pg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lib/pq"
)

// Querier is what both *sql.DB and *sql.Tx offer, so a query helper can run
// inside or outside a transaction.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// InTx runs fn in a transaction, committing if it returns nil and rolling
// back otherwise. A panic in fn rolls back and is re-raised.
func InTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	defer func() {
		if r := recover(); r != nil {
			_ = tx.Rollback()
			panic(r)
		}
	}()

	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(err, fmt.Errorf("rollback: %w", rbErr))
		}

		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}

// IsUniqueViolation reports whether err is Postgres refusing a duplicate key,
// optionally on a named constraint.
func IsUniqueViolation(err error, constraint ...string) bool {
	return isCode(err, "23505", constraint...)
}

// IsTransient reports whether Postgres aborted the transaction for a reason
// that retrying it can fix: it was chosen as a deadlock victim, or it could
// not be serialised against a concurrent one.
func IsTransient(err error) bool {
	return isCode(err, "40P01") || isCode(err, "40001")
}

// IsForeignKeyViolation reports whether err is Postgres refusing a dangling
// reference.
func IsForeignKeyViolation(err error, constraint ...string) bool {
	return isCode(err, "23503", constraint...)
}

func isCode(err error, code string, constraint ...string) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || string(pqErr.Code) != code {
		return false
	}

	return len(constraint) == 0 || pqErr.Constraint == constraint[0]
}
