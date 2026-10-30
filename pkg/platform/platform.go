// Package platform is the shape every module presents to the binary that
// runs it.
//
// The monolith constructs every module against shared infrastructure and
// local adapters; a micro-service constructs one against its own. Either way
// the binary sees only Module and Deps, so it cannot reach into a module, and
// a module cannot tell which binary it is in.
//
// A module's package exposes:
//
//	func Migrations() migrate.Module
//	func New(config Config, deps platform.Deps, ports Ports) (*Module, error)
//	func (*Module) Port() contracts/<module>.Port   // if it provides one
//
// Migrations is a package function rather than a method because migrating
// must not need what constructing a module needs: the migration job has a
// database and nothing else.
//
// where Ports holds the contract ports it consumes. Construction order
// follows the port graph, which is acyclic so that an order exists.
package platform

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"

	"github.com/valkey-io/valkey-go"

	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// Deps is the infrastructure a module is built on.
type Deps struct {
	// DB holds the module's schema. In the monolith every module shares one
	// database; in micro-services each has its own. A module must work
	// either way, so it never touches a schema other than its own.
	DB *sql.DB
	// DSN reaches the same database, for connections database/sql cannot
	// pool, such as the outbox relay's LISTEN.
	DSN string
	// Bus carries events. Modules publish through their outbox and
	// subscribe here.
	Bus bus.Bus
	// Blob is object storage, for the modules that move media.
	Blob blob.Store
	// Auth identifies callers; pass it to the generated Register.
	Auth *authn.Authenticator
	// Logger is the module's logger, already tagged with its name.
	Logger *slog.Logger
	// Valkey is optional shared fast state: what replicas of a module must
	// agree on faster than the database answers, such as playback's live
	// sessions. Nil when none is configured; a module that needs it refuses
	// to start, and one that can do without falls back to memory. Modules
	// keep their keys under their own name, as they do their schema.
	Valkey valkey.Client

	// Telemetry are the providers the module records through, whose
	// resource names the module as the service in either build. A module
	// hands them to its root package's InitTelemetry first thing in New;
	// zero keeps the global providers, as unit tests want.
	Telemetry telemetry.Providers
}

// Module is what a binary runs.
type Module interface {
	// Name is the module's catalogue name, which is also its schema.
	Name() string
	// Register adds the module's HTTP routes. The binary installs the error
	// middleware and instrumentation around the whole mux.
	Register(mux *http.ServeMux)
	// Subscribe registers the module's event handlers. Every module
	// subscribes before any module starts, so no event published during
	// startup finds a consumer missing.
	Subscribe() error
	// Run starts the module's background work — the outbox relay, sweeps,
	// workers — and blocks until ctx ends.
	Run(ctx context.Context) error
}
