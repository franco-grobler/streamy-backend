// Package migrate applies a module's embedded SQL migrations.
//
// Each module embeds its migrations/<module> directory and records what has
// run in <schema>.schema_migrations, so modules migrate independently in
// micro-services and side by side in the monolith's one database. Migrations
// are authored with Atlas (scripts/migrations.sh) and applied by this package,
// not by Atlas, so the binaries need no external tool.
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"io/fs"
	"regexp"
	"slices"
)

// Module is one module's migrations.
type Module struct {
	// Schema owns the revision table, and names the advisory lock.
	Schema string
	// FS holds the migrations as *.sql files whose names sort in the order
	// they must run; Atlas names them by timestamp.
	FS fs.FS
}

var identifier = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// Pending lists the migrations not yet applied, without applying them.
func Pending(ctx context.Context, db *sql.DB, m Module) ([]string, error) {
	if err := prepare(ctx, db, m.Schema); err != nil {
		return nil, err
	}

	return pending(ctx, db, m)
}

// Apply runs every pending migration, each in its own transaction with its
// revision row, so a failure part way leaves neither the change nor its
// record behind. It returns the migrations applied.
//
// Concurrent callers for the same schema are serialised by an advisory lock:
// a Helm hook and a manually run migrator, or several replicas starting at
// once, apply each migration once.
func Apply(ctx context.Context, db *sql.DB, m Module) ([]string, error) {
	if !identifier.MatchString(m.Schema) {
		return nil, fmt.Errorf("migrate: invalid schema name %q", m.Schema)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("migrate %s: connect: %w", m.Schema, err)
	}
	defer func() { _ = conn.Close() }()

	lock := lockKey(m.Schema)
	if _, err := conn.ExecContext(ctx, "select pg_advisory_lock($1)", lock); err != nil {
		return nil, fmt.Errorf("migrate %s: lock: %w", m.Schema, err)
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "select pg_advisory_unlock($1)", lock) }()

	// Even "if not exists" DDL races in the catalogue, so the revision table
	// is prepared under the lock too.
	if err := prepare(ctx, db, m.Schema); err != nil {
		return nil, err
	}

	// Read what is pending only once the lock is held, so a migration the
	// previous holder applied is not applied again.
	todo, err := pending(ctx, db, m)
	if err != nil {
		return nil, err
	}

	for _, version := range todo {
		if err := apply(ctx, conn, m, version); err != nil {
			return nil, fmt.Errorf("migrate %s: apply %s: %w", m.Schema, version, err)
		}
	}

	return todo, nil
}

func prepare(ctx context.Context, db *sql.DB, schema string) error {
	if !identifier.MatchString(schema) {
		return fmt.Errorf("migrate: invalid schema name %q", schema)
	}

	// The schema is created here, not only by the first migration, because
	// the revision table has to live in it before that migration has run.
	_, err := db.ExecContext(ctx, `create schema if not exists `+schema+`;
		create table if not exists `+schema+`.schema_migrations (
			version text primary key,
			applied_at timestamptz not null default now()
		)`)
	if err != nil {
		return fmt.Errorf("migrate %s: prepare revision table: %w", schema, err)
	}

	return nil
}

func pending(ctx context.Context, db *sql.DB, m Module) ([]string, error) {
	files, err := fs.Glob(m.FS, "*.sql")
	if err != nil {
		return nil, fmt.Errorf("migrate %s: list migrations: %w", m.Schema, err)
	}
	slices.Sort(files)

	rows, err := db.QueryContext(ctx, "select version from "+m.Schema+".schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("migrate %s: read applied migrations: %w", m.Schema, err)
	}
	defer func() { _ = rows.Close() }()

	applied := map[string]bool{}
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("migrate %s: read applied migrations: %w", m.Schema, err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("migrate %s: read applied migrations: %w", m.Schema, err)
	}

	todo := make([]string, 0, len(files))
	for _, f := range files {
		if !applied[f] {
			todo = append(todo, f)
		}
	}

	return todo, nil
}

func apply(ctx context.Context, conn *sql.Conn, m Module, version string) error {
	statements, err := fs.ReadFile(m.FS, version)
	if err != nil {
		return err
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, string(statements)); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		"insert into "+m.Schema+".schema_migrations (version) values ($1)", version,
	); err != nil {
		return err
	}

	return tx.Commit()
}

// lockKey derives a stable advisory lock key from the schema name.
func lockKey(schema string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("streamy-migrate:" + schema))

	return int64(h.Sum64()) //nolint:gosec // Wrapping is fine; it is a hash.
}
