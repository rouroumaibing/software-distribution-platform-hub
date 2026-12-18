package common

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// IsUniqueViolation reports whether err is PostgreSQL SQLSTATE 23505
// (unique_violation). Callers map it to a 409 instead of leaking the driver
// error as a 500: the request was well-formed, it just collides with a row
// that already exists. gorm wraps the driver error, so errors.As is used and
// the SQLSTATE text is the fallback (same shape as db.pgErrCodeIs).
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return err != nil && strings.Contains(err.Error(), "SQLSTATE 23505")
}
