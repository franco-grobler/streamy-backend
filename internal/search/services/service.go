// Package services implements the search module: the index and its queries
// over the module's own schema, the consumers that keep it current from other
// modules' events, hydration through the owning modules' ports, suggestions,
// and rebuilds.
package services

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/search"
	"github.com/franco-grobler/streamy-backend/internal/search/models"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Schema is the module's database schema.
const Schema = "search"

// Ports are the contract ports search consumes: four for hydration, and
// recommendations to order completions.
type Ports struct {
	Users           userscontract.Port
	Video           videocontract.Port
	Playlists       playlistscontract.Port
	Engagement      engagementcontract.Port
	Recommendations recommendationscontract.Port
}

var _ models.SearchService = (*Service)(nil)

// Service implements models.SearchService, the event consumers, the rebuild
// worker, and the query behind the published port.
type Service struct {
	db      *sql.DB
	outbox  *outbox.Outbox
	ports   Ports
	config  search.Config
	logger  *slog.Logger
	now     func() time.Time
	metrics metrics
	// wake nudges the rebuild worker when a job is queued.
	wake chan struct{}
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
func New(db *sql.DB, ports Ports, config search.Config, opts ...Option) (*Service, error) {
	if db == nil || ports.Users == nil || ports.Video == nil || ports.Playlists == nil ||
		ports.Engagement == nil || ports.Recommendations == nil {
		return nil, errors.New(
			"search: a database and the users, video, playlists, engagement and " +
				"recommendations ports are required",
		)
	}

	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	s := &Service{
		db:     db,
		outbox: ob,
		ports:  ports,
		config: config.WithDefaults(),
		logger: search.Logger,
		now:    time.Now,
		wake:   make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(s)
	}
	s.metrics = newMetrics()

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

// inflight tracks the events being applied, for the staleness gauge. It is
// process-wide, as the gauge is: each entry is when the event occurred, on the
// wall clock, so the gauge needs no service's clock to age it.
type inflight struct {
	mu     sync.Mutex
	events map[uuid.UUID]time.Time
}

// flight is every event being applied in this process.
var flight = &inflight{events: map[uuid.UUID]time.Time{}}

// track records that an event which occurred at, by the service's clock,
// is being applied.
func (s *Service) track(id uuid.UUID, at time.Time) {
	flight.mu.Lock()
	defer flight.mu.Unlock()
	flight.events[id] = time.Now().Add(-s.now().Sub(at))
}

func (f *inflight) done(id uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.events, id)
}

// oldest is the occurred_at of the oldest event being applied, if any.
func (f *inflight) oldest() (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var (
		oldest time.Time
		found  bool
	)
	for _, at := range f.events {
		if !found || at.Before(oldest) {
			oldest, found = at, true
		}
	}

	return oldest, found
}

// staleness is registered once per process: a gauge observed by several
// callbacks would report whichever ran last.
var staleness sync.Once

type metrics struct {
	queryDuration     metric.Float64Histogram
	results           metric.Int64Histogram
	hydrationDuration metric.Float64Histogram
	suggestDuration   metric.Float64Histogram
	indexLag          metric.Float64Histogram
	visibilityLag     metric.Float64Histogram
	reindexDuration   metric.Float64Histogram
	suggestFallbacks  metric.Int64Counter
	degraded          metric.Int64Counter
}

// newMetrics creates the instruments docs/design/search.md lists, the
// suggest fallback counter it names, and streamy.degraded.responses from
// docs/design/telemetry.md. Creation only fails for an invalid name, which
// these are not, and the API returns a usable no-op instrument alongside the
// error.
func newMetrics() metrics {
	m := search.Meter
	seconds := metric.WithUnit("s")

	query, _ := m.Float64Histogram("streamy.search.query.duration", seconds,
		metric.WithDescription("Index query time, by result count and entity type."))
	results, _ := m.Int64Histogram("streamy.search.results",
		metric.WithDescription("Results per query, zeroes included."),
		metric.WithExplicitBucketBoundaries(0, 1, 2, 5, 10, 20, 50))
	hydration, _ := m.Float64Histogram("streamy.search.hydration.duration", seconds,
		metric.WithDescription("The port-call half of a query."))
	suggest, _ := m.Float64Histogram("streamy.search.suggest.duration", seconds,
		metric.WithDescription("Typeahead, including the ranking hop."))
	lag, _ := m.Float64Histogram("streamy.search.index.lag", seconds,
		metric.WithDescription("A video being published to being findable."))
	visibility, _ := m.Float64Histogram("streamy.search.visibility.propagation.lag", seconds,
		metric.WithDescription("A video being hidden to being unfindable: the exposure window."))
	reindex, _ := m.Float64Histogram("streamy.search.reindex.duration", seconds,
		metric.WithDescription("Cost of a rebuild."))
	fallbacks, _ := m.Int64Counter("streamy.recommendations.suggest.fallbacks",
		metric.WithDescription("Completions served in local order because the ranking was late."))
	degraded, _ := m.Int64Counter("streamy.degraded.responses",
		metric.WithDescription("Responses served without optional data, by provider."))
	staleness.Do(func() {
		gauge, _ := m.Float64ObservableGauge("streamy.search.index.staleness", seconds,
			metric.WithDescription("Age of the oldest event being applied to the index."))
		_, _ = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
			age := 0.0
			if oldest, ok := flight.oldest(); ok {
				age = time.Since(oldest).Seconds()
			}
			o.ObserveFloat64(gauge, age)

			return nil
		}, gauge)
	})

	return metrics{
		queryDuration:     query,
		results:           results,
		hydrationDuration: hydration,
		suggestDuration:   suggest,
		indexLag:          lag,
		visibilityLag:     visibility,
		reindexDuration:   reindex,
		suggestFallbacks:  fallbacks,
		degraded:          degraded,
	}
}

// degrade records that a response is being served without what provider
// would have added.
func (s *Service) degrade(ctx context.Context, provider, operation string, err error) {
	s.logger.WarnContext(ctx, "serving without hydrated data", "provider", provider,
		"operation", operation, "error", err)
	s.metrics.degraded.Add(ctx, 1, metric.WithAttributes(
		attribute.String("streamy.module", "search"),
		attribute.String("streamy.provider", provider),
	))
}

// parseID reads an identifier from a contract message.
func parseID(text string) (uuid.UUID, bool) {
	id, err := uuid.Parse(text)
	return id, err == nil
}

// parseIDs collapses duplicates and drops malformed identifiers.
func parseIDs(raw []string) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(raw))
	ids := make([]uuid.UUID, 0, len(raw))
	for _, r := range raw {
		id, err := uuid.Parse(r)
		if err != nil || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}

	return ids
}
