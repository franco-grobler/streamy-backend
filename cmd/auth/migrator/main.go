// Package main applies the auth service's database migrations.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"

	_ "github.com/lib/pq"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	authmigrations "github.com/franco-grobler/streamy-backend/migrations/auth"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
)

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

	module := migrate.Module{Schema: "auth", FS: authmigrations.FS()}

	if dryRun {
		pending, err := migrate.Pending(ctx, db, module)
		if err != nil {
			return err
		}
		for _, version := range pending {
			log.Printf("would apply %s", version)
		}
		return nil
	}

	applied, err := migrate.Apply(ctx, db, module)
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		log.Print("database is up to date")
	}
	for _, version := range applied {
		log.Printf("applied %s", version)
	}

	return nil
}
