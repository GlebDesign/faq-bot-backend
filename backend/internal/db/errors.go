package db

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

func WrapError(message string, err error) error {
	if err == nil {
		return nil
	}
	return &databaseError{message: message, cause: err}
}

type databaseError struct {
	message string
	cause   error
}

func (e *databaseError) Error() string { return e.message }
func (e *databaseError) Unwrap() error { return e.cause }

func DefiniteCommitFailure(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return len(pgErr.Code) >= 2 && (pgErr.Code[:2] == "23" || pgErr.Code == "40001" || pgErr.Code == "40P01")
}
