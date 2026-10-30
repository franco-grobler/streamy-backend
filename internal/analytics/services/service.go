// Package services implements the analytics module: the ingest buffer the
// event consumers feed, the rollup pipeline, partition and window
// maintenance, and the reporting queries over the rollups.
package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Schema is the module's database schema.
const Schema = "analytics"

// Ports are the contract ports analytics consumes, on the reporting path
// only: nothing on the ingest path calls a port.
type Ports struct {
	// Users authorises a creator against a channel.
	Users userscontract.Port
	// Video authorises a creator against a video and labels reports.
	Video videocontract.Port
}

// Service is the analytics module's logic.
type Service struct {
	db     *sql.DB
	outbox *outbox.Outbox
	ports  Ports
	config analytics.Config
	logger *slog.Logger
	now    func() time.Time

	queue   chan *submission
	stopped chan struct{}
	stop    sync.Once

	limiter *limiter
}

// Option adjusts a Service.
type Option func(*Service)

// WithClock replaces the wall clock, for tests of windows and retention.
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
func New(db *sql.DB, ports Ports, config analytics.Config, opts ...Option) (*Service, error) {
	if db == nil || ports.Users == nil || ports.Video == nil {
		return nil, errors.New("analytics: a database and the users and video ports are required")
	}

	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	config = config.WithDefaults()
	s := &Service{
		db:      db,
		outbox:  ob,
		ports:   ports,
		config:  config,
		logger:  analytics.Logger,
		now:     func() time.Time { return time.Now().UTC() },
		queue:   make(chan *submission, config.Ingest.Queue),
		stopped: make(chan struct{}),
	}
	for _, opt := range opts {
		opt(s)
	}
	s.limiter = newLimiter(config.Beacons.PerMinute, s.now)

	return s, nil
}

// Outbox is the module's outbox. analytics publishes nothing, but the relay
// runs as every module's does, and the catalogue consumers record what they
// have processed through it.
func (s *Service) Outbox() *outbox.Outbox { return s.outbox }

// clock is the current time, truncated to what Postgres stores.
func (s *Service) clock() time.Time { return s.now().UTC().Truncate(time.Microsecond) }

// inTx runs fn in a transaction.
func (s *Service) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return pg.InTx(ctx, s.db, fn)
}

// parseID reads an identifier from a contract message.
func parseID(text string) (uuid.UUID, bool) {
	id, err := uuid.Parse(text)
	return id, err == nil
}

// optionalID reads an identifier that may be absent or malformed.
func optionalID(text string) *uuid.UUID {
	if id, ok := parseID(text); ok {
		return &id
	}

	return nil
}

// occurredAt is when the event's change happened: the payload's own
// timestamp, or the envelope's when the payload carries none.
func occurredAt(ts *timestamppb.Timestamp, msg bus.Message) time.Time {
	if ts != nil && ts.IsValid() && !ts.AsTime().IsZero() {
		return ts.AsTime().UTC().Truncate(time.Microsecond)
	}

	return msg.OccurredAt.UTC().Truncate(time.Microsecond)
}

// wrap prefixes a query failure.
func wrap(what string, err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("analytics: %s: %w", what, err)
}
