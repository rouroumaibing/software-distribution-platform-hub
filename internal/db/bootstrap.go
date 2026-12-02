package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// maintenanceDB is the always-present database used to bootstrap a missing
// target database (CREATE DATABASE cannot run inside a transaction and must
// connect to an existing database).
const maintenanceDB = "postgres"

// isMissingDatabaseError reports whether err is PostgreSQL SQLSTATE 3D000
// (invalid_catalog_name: the database in the DSN does not exist). pgx reports
// it as *pgconn.PgError; gorm may wrap it, so the SQLSTATE text is the fallback.
func isMissingDatabaseError(err error) bool {
	return pgErrCodeIs(err, "3D000")
}

// isDuplicateDatabaseError reports whether err is SQLSTATE 42P04
// (duplicate_database). Multi-replica cold start races on CREATE DATABASE:
// the loser must treat "already created by a peer" as success, not a crash.
func isDuplicateDatabaseError(err error) bool {
	return pgErrCodeIs(err, "42P04")
}

func pgErrCodeIs(err error, code string) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == code
	}
	return err != nil && strings.Contains(err.Error(), "SQLSTATE "+code)
}

// quoteIdent renders a PostgreSQL identifier safely (double quotes, doubled
// inner quotes) — CREATE DATABASE does not accept bind parameters.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// createDatabaseIfMissing connects to the maintenance database with the same
// credentials as dsn and creates the DSN's target database when absent.
// Returns true when the database was created. The target database is never
// "postgres" itself — connecting to the maintenance db to create it makes no
// sense, so that case is a no-op.
func createDatabaseIfMissing(dsn string) (bool, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return false, fmt.Errorf("parse dsn for bootstrap: %w", err)
	}
	dbname := cfg.Database
	if dbname == "" || dbname == maintenanceDB {
		return false, nil
	}
	cfg.Database = maintenanceDB
	conn, err := sql.Open("pgx", stdlib.RegisterConnConfig(cfg))
	if err != nil {
		return false, fmt.Errorf("open maintenance db for bootstrap: %w", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var exists bool
	if err := conn.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, dbname,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check database %q existence: %w", dbname, err)
	}
	if exists {
		return false, nil
	}
	if _, err := conn.ExecContext(ctx,
		fmt.Sprintf(`CREATE DATABASE %s`, quoteIdent(dbname)),
	); err != nil && !isDuplicateDatabaseError(err) {
		return false, fmt.Errorf("create database %q: %w", dbname, err)
	}
	return true, nil
}
