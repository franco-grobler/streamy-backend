// Package services implements the notifications module's logic and queries
// over its own schema: the inbox, preferences, devices and bell levels, the
// event consumers, the leased fan-out workers and the push queue.
package services

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/lib/pq"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/notifications"
	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Schema is the module's database schema. It is singular, as the catalogue
// names it.
const Schema = "notification"

// Ports are the contract ports notifications consumes.
type Ports struct {
	// Users resolves a channel to the user who owns it, and labels the inbox.
	Users userscontract.Port
	// Video finds the channel behind a failed encode, and labels the inbox.
	Video videocontract.Port
	// Engagement enumerates a channel's subscribers, a page at a time.
	Engagement engagementcontract.Port
	// Recommendations filters a fan-out page by the personalised level. It
	// is optional: without it, or when it fails, personalised subscribers
	// are notified as if they had chosen all.
	Recommendations recommendationscontract.Port
}

var _ models.InboxService = (*Service)(nil)

// Service implements models.InboxService, the event consumers, the fan-out
// workers, the push queue and the sweeps.
type Service struct {
	db       *sql.DB
	outbox   *outbox.Outbox
	ports    Ports
	config   notifications.Config
	logger   *slog.Logger
	now      func() time.Time
	pusher   Pusher
	instance string
	// wake nudges an idle fan-out worker when a job is created, so a
	// publication does not wait out a poll interval.
	wake chan struct{}
}

// Option adjusts a Service.
type Option func(*Service)

// WithClock replaces the wall clock, for tests of leases, retention and
// quiet hours.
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

// WithPusher sets the push transport. The default only logs: the transport
// is a delivery adapter rather than a design concern.
func WithPusher(p Pusher) Option {
	return func(s *Service) {
		if p != nil {
			s.pusher = p
		}
	}
}

// New returns the service. Unset tunables in config take their defaults.
func New(
	db *sql.DB,
	ports Ports,
	config notifications.Config,
	opts ...Option,
) (*Service, error) {
	if db == nil || ports.Users == nil || ports.Video == nil || ports.Engagement == nil {
		return nil, errors.New(
			"notifications: a database and the users, video and engagement ports are required",
		)
	}

	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	s := &Service{
		db:       db,
		outbox:   ob,
		ports:    ports,
		config:   config.WithDefaults(),
		logger:   notifications.Logger,
		now:      func() time.Time { return time.Now().UTC() },
		instance: uuid.NewV7().String(),
		wake:     make(chan struct{}, 1),
	}
	s.pusher = logPusher{logger: s.logger}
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

// parseID reads an identifier from a contract message.
func parseID(text string) (uuid.UUID, bool) {
	id, err := uuid.Parse(text)
	return id, err == nil
}

// optionalID reads an identifier that may be absent.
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

// nullUUIDs encodes optional identifiers as a uuid[] argument with NULL
// elements, which pq.StringArray cannot express.
type nullUUIDs []*uuid.UUID

// Value implements driver.Valuer.
func (a nullUUIDs) Value() (driver.Value, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, id := range a {
		if i > 0 {
			b.WriteByte(',')
		}
		if id == nil {
			b.WriteString("NULL")
		} else {
			b.WriteString(id.String())
		}
	}
	b.WriteByte('}')

	return b.String(), nil
}

// isRetryable reports a transaction failure that is worth one more try: a
// deadlock or serialisation failure between two concurrent batched writes.
func isRetryable(err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return false
	}

	return pqErr.Code == "40P01" || pqErr.Code == "40001"
}

// wrap prefixes a query failure.
func wrap(what string, err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("notifications: %s: %w", what, err)
}
