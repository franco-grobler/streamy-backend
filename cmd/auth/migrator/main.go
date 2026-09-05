// Package main applies the auth service's database migrations.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"sort"

	_ "github.com/lib/pq"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	authmigrations "github.com/franco-grobler/streamy-backend/migrations/auth"
)

// revisionTable records which migrations have already run. It lives in the
// auth schema alongside the tables it tracks.
const revisionTable = "auth.schema_migrations"

// bootstrap creates the revision table. The auth schema is created by the
// first migration, so the table cannot live there until that has run; it is
// created after the schema exists instead.
const bootstrap = `
CREATE SCHEMA IF NOT EXISTS auth;
CREATE TABLE IF NOT EXISTS ` + revisionTable + ` (
	version TEXT PRIMARY KEY,
	applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
`

func main() {
	dryRun := flag.Bool(
		"dry-run",
		false,
		"report the migrations that would be applied, without applying them",
	)
	flag.Parse()

	if err := run(context.Background(), *dryRun); err != nil {
		log.Fatalf("migration failed: %v", err)
	}
}

func run(ctx context.Context, dryRun bool) error {
	config := auth.GetConfig()

	db, err := sql.Open("postgres", config.DSN())
	if err != nil {
		return fmt.Errorf("failed to open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("failed to reach database: %w", err)
	}

	if _, err := db.ExecContext(ctx, bootstrap); err != nil {
		return fmt.Errorf("failed to prepare the revision table: %w", err)
	}

	applied, err := appliedVersions(ctx, db)
	if err != nil {
		return err
	}

	pending, err := pendingMigrations(applied)
	if err != nil {
		return err
	}

	if len(pending) == 0 {
		log.Print("database is up to date")
		return nil
	}

	for _, version := range pending {
		if dryRun {
			log.Printf("would apply %s", version)
			continue
		}

		if err := apply(ctx, db, version); err != nil {
			return fmt.Errorf("failed to apply %s: %w", version, err)
		}
		log.Printf("applied %s", version)
	}

	return nil
}

// appliedVersions reads the versions already recorded in the database.
func appliedVersions(ctx context.Context, db *sql.DB) (map[string]struct{}, error) {
	rows, err := db.QueryContext(ctx, "SELECT version FROM "+revisionTable)
	if err != nil {
		return nil, fmt.Errorf("failed to read applied migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	applied := make(map[string]struct{})
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("failed to read applied migrations: %w", err)
		}
		applied[version] = struct{}{}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read applied migrations: %w", err)
	}

	return applied, nil
}

// pendingMigrations lists the embedded migrations not yet applied, in the
// order their filenames sort, which is the order their timestamps give them.
func pendingMigrations(applied map[string]struct{}) ([]string, error) {
	entries, err := fs.Glob(authmigrations.FS(), "*.sql")
	if err != nil {
		return nil, fmt.Errorf("failed to list migrations: %w", err)
	}

	sort.Strings(entries)

	pending := make([]string, 0, len(entries))
	for _, entry := range entries {
		if _, done := applied[entry]; done {
			continue
		}
		pending = append(pending, entry)
	}

	return pending, nil
}

// apply runs one migration and records it, in a single transaction, so a
// failure part way through leaves neither the change nor its revision behind.
func apply(ctx context.Context, db *sql.DB, version string) error {
	statements, err := fs.ReadFile(authmigrations.FS(), version)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, string(statements)); err != nil {
		return err
	}

	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO "+revisionTable+" (version) VALUES ($1)",
		version,
	); err != nil {
		return err
	}

	return tx.Commit()
}
