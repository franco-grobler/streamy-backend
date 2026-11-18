// Package pgtest gives integration tests a database of their own.
//
// Tests run against the server named by STREAMY_TEST_DATABASE_DSN and skip
// without it, so the default `go test ./...` needs no database:
//
//	STREAMY_TEST_DATABASE_DSN="postgres://streamy:streamy@localhost:15432/streamy?sslmode=disable" \
//	    go test ./...
//
// Every call to New creates a fresh database on that server and drops it
// when the test ends. Module migrations name their schema outright, so a
// per-test schema would not isolate them; a per-test database does, and lets
// tests in different packages run in parallel.
package pgtest

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"uuid"

	_ "github.com/lib/pq" // The postgres driver.

	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Env names the connection string for the integration server.
const Env = "STREAMY_TEST_DATABASE_DSN"

// DB is a throwaway database.
type DB struct {
	*sql.DB
	// DSN connects to this database, for code that opens its own connection,
	// such as an outbox relay's LISTEN.
	DSN string
}

// New creates an empty database for t, skipping t when no server is
// configured.
func New(t testing.TB) *DB {
	t.Helper()

	dsn := os.Getenv(Env)
	if dsn == "" {
		t.Skipf("set %s to run the database integration tests", Env)
	}

	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("pgtest: open: %v", err)
	}
	defer func() { _ = admin.Close() }()

	name := "test_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")
	if _, err := admin.Exec("create database " + name); err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}

	testDSN, err := withDatabase(dsn, name)
	if err != nil {
		t.Fatalf("pgtest: %v", err)
	}
	// The protocol the builds use, so the tests send arguments as they do.
	testDSN = withProtocol(testDSN)

	db, err := sql.Open("postgres", testDSN)
	if err != nil {
		t.Fatalf("pgtest: open test database: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Close()

		admin, err := sql.Open("postgres", dsn)
		if err != nil {
			return
		}
		defer func() { _ = admin.Close() }()
		_, _ = admin.Exec("drop database if exists " + name + " with (force)")
	})

	return &DB{DB: db, DSN: testDSN}
}

// MustExec runs statements against db, failing t on error.
func (db *DB) MustExec(t testing.TB, statements string) {
	t.Helper()

	if _, err := db.Exec(statements); err != nil {
		t.Fatalf("pgtest: exec: %v", err)
	}
}

// withDatabase swaps the database in a URL or key=value DSN.
func withDatabase(dsn, name string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", fmt.Errorf("parse %s: %w", Env, err)
		}
		u.Path = "/" + name

		return u.String(), nil
	}

	var parts []string
	for _, field := range strings.Fields(dsn) {
		if !strings.HasPrefix(field, "dbname=") {
			parts = append(parts, field)
		}
	}

	return strings.Join(append(parts, "dbname="+name), " "), nil
}

// withProtocol adds pg.Protocol to a URL or key=value DSN.
func withProtocol(dsn string) string {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}

		return dsn + sep + pg.Protocol
	}

	return dsn + " " + pg.Protocol
}
