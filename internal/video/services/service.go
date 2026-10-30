// Package services implements the video module's logic and queries over its
// own schema, object storage, and the users and transcode ports.
package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/video"
	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Schema is the module's database schema.
const Schema = "video"

// Ports are the contract ports video consumes, and only these two.
type Ports struct {
	Users     userscontract.Port
	Transcode transcodecontract.Port
}

var _ models.VideoService = (*Service)(nil)

// Service implements models.VideoService, the event consumers, the sweeps,
// and the batch reads behind the published port.
type Service struct {
	db        *sql.DB
	outbox    *outbox.Outbox
	blob      blob.Store
	users     userscontract.Port
	transcode transcodecontract.Port
	config    video.Config
	logger    *slog.Logger
	now       func() time.Time
	metrics   metrics
}

// Option adjusts a Service.
type Option func(*Service)

// WithClock replaces the wall clock, for tests of scheduling and expiry.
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
func New(
	db *sql.DB,
	store blob.Store,
	ports Ports,
	config video.Config,
	opts ...Option,
) (*Service, error) {
	if db == nil || store == nil || ports.Users == nil || ports.Transcode == nil {
		return nil, errors.New(
			"video: a database, a store, and the users and transcode ports are required",
		)
	}

	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	s := &Service{
		db:        db,
		outbox:    ob,
		blob:      store,
		users:     ports.Users,
		transcode: ports.Transcode,
		config:    config.WithDefaults(),
		logger:    video.Logger,
		now:       func() time.Time { return time.Now().UTC() },
		metrics:   newMetrics(),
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

type metrics struct {
	transitions    metric.Int64Counter
	uploadDuration metric.Float64Histogram
	uploadBytes    metric.Int64Histogram
	uploadParts    metric.Int64Histogram
	abandoned      metric.Int64Counter
	batchSize      metric.Int64Histogram
}

// newMetrics creates the instruments docs/design/video.md lists. Creation
// only fails for an invalid name, which these are not, and the API returns
// a usable no-op instrument alongside the error.
func newMetrics() metrics {
	m := video.Meter
	transitions, _ := m.Int64Counter("streamy.video.state.transitions",
		metric.WithDescription("Video lifecycle transitions, by from-state and to-state."))
	duration, _ := m.Float64Histogram("streamy.upload.duration", metric.WithUnit("s"),
		metric.WithDescription("Upload session start to complete."))
	bytes, _ := m.Int64Histogram("streamy.upload.bytes", metric.WithUnit("By"),
		metric.WithDescription("Size of completed source uploads."))
	parts, _ := m.Int64Histogram("streamy.upload.parts",
		metric.WithDescription("Parts per completed upload session."))
	abandoned, _ := m.Int64Counter("streamy.upload.abandoned",
		metric.WithDescription("Upload sessions swept without completing."))
	batch, _ := m.Int64Histogram("streamy.video.hydration.batch_size",
		metric.WithDescription("Videos requested per GetVideos call."))

	return metrics{
		transitions:    transitions,
		uploadDuration: duration,
		uploadBytes:    bytes,
		uploadParts:    parts,
		abandoned:      abandoned,
		batchSize:      batch,
	}
}

// transition moves v to the next state inside tx, refusing a move the
// lifecycle does not allow. It is the only code that writes status.
func (s *Service) transition(
	ctx context.Context,
	tx *sql.Tx,
	v *models.Video,
	to models.Status,
) error {
	if err := models.Transition(v.Status, to); err != nil {
		return err
	}

	now := s.clock()
	if _, err := tx.ExecContext(ctx,
		`update video.videos set status = $2, updated_at = $3 where id = $1`,
		v.ID.String(), string(to), now,
	); err != nil {
		return fmt.Errorf("video: set status: %w", err)
	}

	s.recordTransition(ctx, v.Status, to)
	v.Status = to
	v.UpdatedAt = now

	return nil
}

// inTx runs fn in a transaction.
func (s *Service) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return pg.InTx(ctx, s.db, fn)
}

// parseID reads an identifier from a contract message.
func parseID(text string) (uuid.UUID, bool) {
	id, err := uuid.Parse(text)
	return id, err == nil
}
