// Package module presents comments to the binary that runs it: the monolith,
// alongside every other module, or a comments service on its own.
package module

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/comments"
	"github.com/franco-grobler/streamy-backend/internal/comments/api"
	"github.com/franco-grobler/streamy-backend/internal/comments/services"
	commentsmigrations "github.com/franco-grobler/streamy-backend/migrations/comments"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// schema is the module's catalogue name and its schema.
const schema = "comments"

// The consumer names recorded against each processed event.
const (
	consumerVideoDeleted      = "comments.video-deleted"
	consumerVisibilityChanged = "comments.visibility-changed"
	consumerProfileDeleted    = "comments.profile-deleted"
)

// Ports are the contracts comments consumes.
//
// engagement is not among them, although the catalogue lists
// engagement.GetViewerState: that port answers video ratings and
// subscriptions, neither of which a comment shows, and a viewer's comment
// ratings are this module's own rows.
type Ports struct {
	// Users hydrates authors in one batched GetChannels call per page, and
	// finds the caller's channel to comment as and to check creator rights.
	Users userscontract.Port
	// Video answers who may see a video and which channel owns it.
	Video videocontract.Port
}

// Module is the comments module.
type Module struct {
	deps    platform.Deps
	logger  *slog.Logger
	outbox  *outbox.Outbox
	store   *services.Store
	handler api.Handler
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config comments.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	comments.InitTelemetry(deps.Telemetry)

	switch {
	case deps.DB == nil:
		return nil, errors.New("comments: a database is required")
	case deps.Auth == nil:
		return nil, errors.New("comments: an authenticator is required")
	case ports.Users == nil:
		return nil, errors.New("comments: the users port is required")
	case ports.Video == nil:
		return nil, errors.New("comments: the video port is required")
	}

	ob, err := outbox.New(schema)
	if err != nil {
		return nil, fmt.Errorf("comments: %w", err)
	}

	logger := deps.Logger
	if logger == nil {
		logger = comments.Logger
	}

	store := services.NewStore(deps.DB, ob, config.Moderation.SuspectedPatterns)

	return &Module{
		deps:    deps,
		logger:  logger,
		outbox:  ob,
		store:   store,
		handler: api.NewService(store, store, ports.Users, ports.Video),
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return schema }

// Migrations are comments' schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: schema, FS: commentsmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module.
func (m *Module) Subscribe() error {
	if m.deps.Bus == nil {
		return errors.New("comments: a bus is required to subscribe")
	}

	for subject, handler := range map[string]bus.Handler{
		videocontract.SubjectDeleted: outbox.On(m.outbox, m.deps.DB, consumerVideoDeleted,
			m.deleteVideo),
		videocontract.SubjectVisibilityChanged: outbox.On(m.outbox, m.deps.DB,
			consumerVisibilityChanged, m.visibilityChanged),
		userscontract.SubjectProfileDeleted: outbox.On(m.outbox, m.deps.DB, consumerProfileDeleted,
			m.deleteProfile),
	} {
		if err := m.deps.Bus.Subscribe(subject, schema, handler); err != nil {
			return fmt.Errorf("comments: subscribe %s: %w", subject, err)
		}
	}

	return nil
}

func (m *Module) deleteVideo(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *videocontract.VideoDeleted,
) error {
	id, err := uuid.Parse(p.GetVideoId())
	if err != nil {
		return bus.Permanent(fmt.Errorf("video.deleted: video_id: %w", err))
	}

	return m.store.DeleteVideo(ctx, tx, id)
}

func (m *Module) visibilityChanged(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoVisibilityChanged,
) error {
	id, err := uuid.Parse(p.GetVideoId())
	if err != nil {
		return bus.Permanent(fmt.Errorf("video.visibility.changed: video_id: %w", err))
	}

	hidden := p.GetCurrent() == videocontract.Visibility_VISIBILITY_PRIVATE
	return m.store.SetVisibility(ctx, tx, id, hidden, occurredAt(msg, p.GetOccurredAt()))
}

func (m *Module) deleteProfile(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *userscontract.UsersProfileDeleted,
) error {
	user, err := uuid.Parse(p.GetUserId())
	if err != nil {
		return bus.Permanent(fmt.Errorf("profile.deleted: user_id: %w", err))
	}

	channels := make([]uuid.UUID, 0, len(p.GetChannelIds()))
	for _, raw := range p.GetChannelIds() {
		id, err := uuid.Parse(raw)
		if err != nil {
			return bus.Permanent(fmt.Errorf("profile.deleted: channel_ids: %w", err))
		}
		channels = append(channels, id)
	}

	return m.store.DeleteProfile(ctx, tx, user, channels, occurredAt(msg, p.GetOccurredAt()))
}

// occurredAt prefers the payload's time and falls back to the envelope's.
func occurredAt(msg bus.Message, at *timestamppb.Timestamp) time.Time {
	if at != nil {
		return at.AsTime()
	}

	return msg.OccurredAt
}

// Run implements platform.Module: the outbox relay, and the observation of
// the moderation backlog for as long as the module runs.
func (m *Module) Run(ctx context.Context) error {
	registration, err := comments.Meter.RegisterCallback(m.observeQueue, comments.QueueDepth)
	if err != nil {
		return fmt.Errorf("comments: observe queue depth: %w", err)
	}
	defer func() { _ = registration.Unregister() }()

	return m.outbox.Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
		DSN:           m.deps.DSN,
		Logger:        m.logger,
		MeterProvider: m.deps.Telemetry.Meter,
	}).Run(ctx)
}

// observeQueue reports the backlog on each collection. A failed read skips
// the observation rather than reporting a false zero.
func (m *Module) observeQueue(ctx context.Context, o metric.Observer) error {
	n, err := m.store.QueueDepth(ctx)
	if err != nil {
		m.logger.WarnContext(ctx, "comments: reading queue depth failed", "error", err)
		return nil
	}

	o.ObserveInt64(comments.QueueDepth, n)
	return nil
}

// Port is the local adapter other modules call comments through.
func (m *Module) Port() commentscontract.Port {
	return NewPort(m.store)
}
