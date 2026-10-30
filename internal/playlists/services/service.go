// Package services implements the playlists module's logic and queries over
// its own schema, the users and video ports, and the events that keep the
// Liked Videos projection and item availability current.
package services

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/playlists"
	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Schema is the module's database schema. The catalogue names it in the
// singular.
const Schema = "playlist"

// Ports are the contract ports playlists consumes, and only these two.
type Ports struct {
	Users userscontract.Port
	Video videocontract.Port
}

var _ models.PlaylistService = (*Service)(nil)

// Service implements models.PlaylistService, the event consumers, and the
// batch read behind the published port.
type Service struct {
	db      *sql.DB
	outbox  *outbox.Outbox
	users   userscontract.Port
	video   videocontract.Port
	config  playlists.Config
	logger  *slog.Logger
	now     func() time.Time
	metrics metrics
}

// Option adjusts a Service.
type Option func(*Service)

// WithClock replaces the wall clock, for tests of event ordering and lag.
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// WithLogger sets the logger; the module's own is the default.
func WithLogger(l *slog.Logger) Option {
	return func(s *Service) {
		if l != nil {
			s.logger = l
		}
	}
}

// New returns the service. Unset tunables in config take their defaults.
func New(db *sql.DB, ports Ports, config playlists.Config, opts ...Option) (*Service, error) {
	if db == nil || ports.Users == nil || ports.Video == nil {
		return nil, errors.New("playlists: a database and the users and video ports are required")
	}

	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	s := &Service{
		db:      db,
		outbox:  ob,
		users:   ports.Users,
		video:   ports.Video,
		config:  config.WithDefaults(),
		logger:  playlists.Logger,
		now:     time.Now,
		metrics: newMetrics(),
	}
	for _, opt := range opts {
		opt(s)
	}

	return s, nil
}

// Outbox is the module's outbox, for the relay and the consumers.
func (s *Service) Outbox() *outbox.Outbox { return s.outbox }

// clock is the current time, truncated to what Postgres stores so that a
// value read back compares equal to the one written.
func (s *Service) clock() time.Time { return s.now().UTC().Truncate(time.Microsecond) }

// inTx runs fn in a transaction.
func (s *Service) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return pg.InTx(ctx, s.db, fn)
}

type metrics struct {
	itemsAdded     metric.Int64Counter
	reorder        metric.Float64Histogram
	rebalances     metric.Int64Counter
	projectionLag  metric.Float64Histogram
	hydrationCalls metric.Int64Histogram
	degraded       metric.Int64Counter
}

// newMetrics creates the instruments docs/design/playlists.md lists, plus
// streamy.degraded.responses from docs/design/telemetry.md. Creation only
// fails for an invalid name, which these are not, and the API returns a
// usable no-op instrument alongside the error.
func newMetrics() metrics {
	m := playlists.Meter
	added, _ := m.Int64Counter("streamy.playlists.items.added",
		metric.WithDescription("Items added to playlists, by playlist kind."))
	reorder, _ := m.Float64Histogram("streamy.playlists.reorder.duration", metric.WithUnit("s"),
		metric.WithDescription("Cost of moving one item; should not scale with list size."))
	rebalances, _ := m.Int64Counter("streamy.playlists.rebalances",
		metric.WithDescription("Playlists renumbered because the sparse ordering ran out of room."))
	lag, _ := m.Float64Histogram("streamy.playlists.projection.lag", metric.WithUnit("s"),
		metric.WithDescription("A rating being written to Liked Videos being updated."))
	calls, _ := m.Int64Histogram("streamy.playlists.page.hydration.calls",
		metric.WithDescription("Port calls made to hydrate one page; should be a constant."),
		metric.WithExplicitBucketBoundaries(0, 1, 2, 3, 4, 5, 10))
	degraded, _ := m.Int64Counter("streamy.degraded.responses",
		metric.WithDescription("Responses served without optional data, by provider."))

	return metrics{
		itemsAdded:     added,
		reorder:        reorder,
		rebalances:     rebalances,
		projectionLag:  lag,
		hydrationCalls: calls,
		degraded:       degraded,
	}
}

// degrade records that a response is being served without what provider
// would have added.
func (s *Service) degrade(ctx context.Context, provider, operation string, err error) {
	s.logger.WarnContext(ctx, "serving without hydrated data", "provider", provider,
		"operation", operation, "error", err)
	s.metrics.degraded.Add(ctx, 1, metric.WithAttributes(
		attribute.String("streamy.module", "playlists"),
		attribute.String("streamy.provider", provider),
	))
}

// recordCalls records how many port calls one page cost.
func (s *Service) recordCalls(ctx context.Context, page string, n int) {
	s.metrics.hydrationCalls.Record(ctx, int64(n),
		metric.WithAttributes(attribute.String("streamy.playlists.page", page)))
}

// parseID reads an identifier from a contract message.
func parseID(text string) (uuid.UUID, bool) {
	id, err := uuid.Parse(text)
	return id, err == nil
}
