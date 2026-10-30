// Package module presents feed to the binary that runs it.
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

	"github.com/franco-grobler/streamy-backend/internal/feed"
	"github.com/franco-grobler/streamy-backend/internal/feed/api"
	"github.com/franco-grobler/streamy-backend/internal/feed/services"
	feedmigrations "github.com/franco-grobler/streamy-backend/migrations/feed"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// Schema is the module's catalogue name and database schema.
const Schema = "feed"

// Ports are the ports feed consumes, as feed.md lists them. users,
// engagement and comments are hydration and degrade when they fail; video's
// IsVisibleTo drops candidates it cannot vouch for; recommendations is the
// one serial call, with the cache as its only fallback.
type Ports struct {
	Recommendations recommendationscontract.Port
	Video           videocontract.Port
	Users           userscontract.Port
	Engagement      engagementcontract.Port
	Comments        commentscontract.Port
}

// Module is the feed module. It provides no port and publishes nothing.
type Module struct {
	config  feed.Config
	deps    platform.Deps
	logger  *slog.Logger
	outbox  *outbox.Outbox
	cache   *services.Cache
	builder *services.Builder
	handler api.Handler
	now     func() time.Time
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config feed.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	feed.InitTelemetry(deps.Telemetry)

	config.ApplyDefaults()
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if deps.DB == nil || deps.Bus == nil {
		return nil, errors.New("feed: a database and a bus are required")
	}
	if ports.Recommendations == nil || ports.Video == nil || ports.Users == nil ||
		ports.Engagement == nil || ports.Comments == nil {
		return nil, errors.New(
			"feed: the recommendations, video, users, engagement and comments ports are required",
		)
	}

	logger := deps.Logger
	if logger == nil {
		logger = feed.Logger
	}
	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	cache := services.NewCache(deps.DB)
	builder := services.NewBuilder(
		config,
		services.Ports(ports),
		cache,
		services.NewMetrics(),
		logger,
		time.Now,
	)

	return &Module{
		config:  config,
		deps:    deps,
		logger:  logger,
		outbox:  ob,
		cache:   cache,
		builder: builder,
		handler: api.NewService(builder),
		now:     time.Now,
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return Schema }

// Migrations are feed's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: Schema, FS: feedmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Consumer names, which distinguish this module's reactions in
// processed_events.
const (
	consumerVisibility = "feed.visibility-changed"
	consumerDeleted    = "feed.video-deleted"
	consumerChannel    = "feed.channel-updated"
	consumerProfile    = "feed.profile-deleted"
)

// Subscribe implements platform.Module. Every event feed consumes keeps
// FeedCache honest; invalidation is a deletion, which is idempotent and
// commutes, so neither redelivery nor arrival order can leave a stale page.
func (m *Module) Subscribe() error {
	db := m.deps.DB
	for _, s := range []struct {
		subject string
		handler bus.Handler
	}{
		{videocontract.SubjectVisibilityChanged, outbox.On(m.outbox, db, consumerVisibility, m.onVisibility)},
		{videocontract.SubjectDeleted, outbox.On(m.outbox, db, consumerDeleted, m.onDeleted)},
		{userscontract.SubjectChannelUpdated, outbox.On(m.outbox, db, consumerChannel, m.onChannelUpdated)},
		{userscontract.SubjectProfileDeleted, outbox.On(m.outbox, db, consumerProfile, m.onProfileDeleted)},
	} {
		if err := m.deps.Bus.Subscribe(s.subject, Schema, s.handler); err != nil {
			return err
		}
	}

	return nil
}

func parseID(field, raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.UUID{}, bus.Permanent(fmt.Errorf("%s: %w", field, err))
	}

	return id, nil
}

// onVisibility drops cached pages holding the video, whichever way its
// visibility went: a page is rebuilt rather than patched. Every serve asks
// IsVisibleTo anyway; this keeps the cache from holding what it should not.
func (m *Module) onVisibility(
	ctx context.Context, tx *sql.Tx, _ bus.Message, ev *videocontract.VideoVisibilityChanged,
) error {
	id, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}

	return m.cache.InvalidateVideo(ctx, tx, id)
}

// onDeleted drops cached pages holding the video.
func (m *Module) onDeleted(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	ev *videocontract.VideoDeleted,
) error {
	id, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}

	return m.cache.InvalidateVideo(ctx, tx, id)
}

// onChannelUpdated drops cached pages showing the channel, so its name and
// avatar are hydrated afresh.
func (m *Module) onChannelUpdated(
	ctx context.Context, tx *sql.Tx, _ bus.Message, ev *userscontract.UsersChannelUpdated,
) error {
	id, err := parseID("channel_id", ev.GetChannelId())
	if err != nil {
		return err
	}

	return m.cache.InvalidateChannel(ctx, tx, id)
}

// onProfileDeleted drops the viewer's cached pages, and pages showing the
// channels they owned.
func (m *Module) onProfileDeleted(
	ctx context.Context, tx *sql.Tx, _ bus.Message, ev *userscontract.UsersProfileDeleted,
) error {
	id, err := parseID("user_id", ev.GetUserId())
	if err != nil {
		return err
	}
	for _, raw := range ev.GetChannelIds() {
		channel, err := parseID("channel_ids", raw)
		if err != nil {
			return err
		}
		if err := m.cache.InvalidateChannel(ctx, tx, channel); err != nil {
			return err
		}
	}

	return m.cache.InvalidateViewer(ctx, tx, id)
}

// Run implements platform.Module: the sweep that bounds FeedCache. feed
// publishes nothing, so there is no outbox relay to run.
func (m *Module) Run(ctx context.Context) error {
	ticker := time.NewTicker(m.config.Cache.SweepInterval)
	defer ticker.Stop()
	for {
		if _, err := services.Sweep(
			ctx,
			m.cache,
			m.config,
			m.now(),
		); err != nil &&
			ctx.Err() == nil {
			m.logger.Warn("could not sweep the page cache", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
