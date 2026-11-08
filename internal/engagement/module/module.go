// Package module presents engagement to the binary that runs it: the
// monolith, alongside every other module, or an engagement service on its
// own.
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

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/engagement"
	"github.com/franco-grobler/streamy-backend/internal/engagement/api"
	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
	"github.com/franco-grobler/streamy-backend/internal/engagement/services"
	engagementmigrations "github.com/franco-grobler/streamy-backend/migrations/engagement"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// schema is the module's catalogue name and its schema.
const schema = "engagement"

// The consumer names recorded against each processed event.
const (
	consumerViewRecorded   = "engagement.view-recorded"
	consumerVideoDeleted   = "engagement.video-deleted"
	consumerProfileDeleted = "engagement.profile-deleted"
)

// Ports are the contracts engagement consumes.
type Ports struct {
	// Video answers whether a video exists and who may watch it.
	Video videocontract.Port
	// Users hydrates the channels a listing shows.
	Users userscontract.Port
}

// Module is the engagement module.
type Module struct {
	config  engagement.Config
	deps    platform.Deps
	ports   Ports
	logger  *slog.Logger
	outbox  *outbox.Outbox
	store   *services.Store
	handler api.Handler
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config engagement.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	engagement.InitTelemetry(deps.Telemetry)

	switch {
	case deps.DB == nil:
		return nil, errors.New("engagement: a database is required")
	case deps.Auth == nil:
		return nil, errors.New("engagement: an authenticator is required")
	case ports.Video == nil:
		return nil, errors.New("engagement: the video port is required")
	case ports.Users == nil:
		return nil, errors.New("engagement: the users port is required")
	}

	ob, err := outbox.New(schema)
	if err != nil {
		return nil, fmt.Errorf("engagement: %w", err)
	}

	logger := deps.Logger
	if logger == nil {
		logger = engagement.Logger
	}

	store := services.NewStore(deps.DB, ob)

	return &Module{
		config: config,
		deps:   deps,
		ports:  ports,
		logger: logger,
		outbox: ob,
		store:  store,
		handler: api.NewService(store, store, store, ports.Video, ports.Users, api.Options{
			PublicSubscriberLists: config.Subscribers.PublicLists,
		}),
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return schema }

// Migrations are engagement's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: schema, FS: engagementmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Subscribe implements platform.Module.
func (m *Module) Subscribe() error {
	if m.deps.Bus == nil {
		return errors.New("engagement: a bus is required to subscribe")
	}

	for subject, handler := range map[string]bus.Handler{
		playbackcontract.SubjectViewRecorded: m.onViewRecorded(),
		videocontract.SubjectDeleted:         consume(m, consumerVideoDeleted, m.deleteVideoHandler()),
		userscontract.SubjectProfileDeleted:  consume(m, consumerProfileDeleted, m.deleteProfileHandler()),
	} {
		if err := m.deps.Bus.Subscribe(subject, schema, handler); err != nil {
			return fmt.Errorf("engagement: subscribe %s: %w", subject, err)
		}
	}

	return nil
}

// deleteVideoHandler removes what engagement holds about a deleted video.
func (m *Module) deleteVideoHandler() outbox.TypedHandler[*videocontract.VideoDeleted] {
	return func(ctx context.Context, tx *sql.Tx, _ bus.Message, p *videocontract.VideoDeleted) error {
		id, err := uuid.Parse(p.GetVideoId())
		if err != nil {
			return bus.Permanent(fmt.Errorf("video.deleted: video_id: %w", err))
		}
		return m.store.DeleteVideo(ctx, tx, id)
	}
}

// deleteProfileHandler removes everything belonging to a deleted user.
func (m *Module) deleteProfileHandler() outbox.TypedHandler[*userscontract.UsersProfileDeleted] {
	return func(ctx context.Context, tx *sql.Tx, msg bus.Message, p *userscontract.UsersProfileDeleted) error {
		deletion, err := profileDeletion(msg, p)
		if err != nil {
			return bus.Permanent(err)
		}
		return m.store.DeleteProfile(ctx, tx, deletion)
	}
}

type historyKey struct{}

// onViewRecorded counts a view and records it in the viewer's history.
//
// Whether the viewer may watch the video is asked of video before the
// consuming transaction opens, so no transaction is held across a port call.
// If video cannot answer, the view is still counted and only the history
// entry is skipped: the count is the figure that matters, and retrying the
// whole event for an outage could dead-letter the count with it.
func (m *Module) onViewRecorded() bus.Handler {
	apply := consume(
		m,
		consumerViewRecorded,
		func(ctx context.Context, tx *sql.Tx, msg bus.Message, p *playbackcontract.PlaybackViewRecorded) error {
			v, err := view(msg, p)
			if err != nil {
				return bus.Permanent(err)
			}
			v.RecordHistory, _ = ctx.Value(historyKey{}).(bool)
			return m.store.RecordView(ctx, tx, v)
		},
	)

	return func(ctx context.Context, msg bus.Message) error {
		p, err := bus.Decode[playbackcontract.PlaybackViewRecorded](msg)
		if err != nil {
			return bus.Permanent(err)
		}

		return apply(context.WithValue(ctx, historyKey{}, m.watchable(ctx, p)), msg)
	}
}

// watchable reports whether a signed-in viewer may watch the video, false
// for an anonymous one, who has no history, or when video cannot say.
func (m *Module) watchable(ctx context.Context, p *playbackcontract.PlaybackViewRecorded) bool {
	if p.GetViewerId() == "" {
		return false
	}

	res, err := m.ports.Video.IsVisibleTo(ctx, &videocontract.IsVisibleToRequest{
		ViewerId: p.GetViewerId(),
		VideoIds: []string{p.GetVideoId()},
	})
	if err != nil {
		m.logger.WarnContext(ctx, "video: IsVisibleTo failed; counting the view without history",
			"video_id", p.GetVideoId(), "error", err)
		return false
	}

	return res.GetVisible()[p.GetVideoId()]
}

type appliedKey struct{}

// consume is outbox.On, plus the duplicate_events metric: a delivery that
// succeeds without reaching the handler was dropped by the dedupe table.
func consume[T any, PT interface {
	*T
	proto.Message
}](m *Module, consumer string, h outbox.TypedHandler[PT]) bus.Handler {
	inner := outbox.On(m.outbox, m.deps.DB, consumer,
		func(ctx context.Context, tx *sql.Tx, msg bus.Message, p PT) error {
			if applied, ok := ctx.Value(appliedKey{}).(*bool); ok {
				*applied = true
			}
			return h(ctx, tx, msg, p)
		})

	return func(ctx context.Context, msg bus.Message) error {
		var applied bool
		err := inner(context.WithValue(ctx, appliedKey{}, &applied), msg)
		if err == nil && !applied {
			engagement.DuplicateEvents.Add(ctx, 1,
				metric.WithAttributes(attribute.String("consumer", consumer)))
		}

		return err
	}
}

// occurredAt prefers the payload's time and falls back to the envelope's.
func occurredAt(msg bus.Message, at *timestamppb.Timestamp) time.Time {
	if at != nil {
		return at.AsTime()
	}

	return msg.OccurredAt
}

func view(msg bus.Message, p *playbackcontract.PlaybackViewRecorded) (models.View, error) {
	video, err := uuid.Parse(p.GetVideoId())
	if err != nil {
		return models.View{}, fmt.Errorf("view.recorded: video_id: %w", err)
	}

	v := models.View{
		VideoID:    video,
		OccurredAt: occurredAt(msg, p.GetOccurredAt()),
	}
	if raw := p.GetChannelId(); raw != "" {
		channel, err := uuid.Parse(raw)
		if err != nil {
			return models.View{}, fmt.Errorf("view.recorded: channel_id: %w", err)
		}
		v.ChannelID = &channel
	}
	if raw := p.GetViewerId(); raw != "" {
		viewer, err := uuid.Parse(raw)
		if err != nil {
			return models.View{}, fmt.Errorf("view.recorded: viewer_id: %w", err)
		}
		v.ViewerID = &viewer
	}

	return v, nil
}

func profileDeletion(
	msg bus.Message,
	p *userscontract.UsersProfileDeleted,
) (models.ProfileDeletion, error) {
	user, err := uuid.Parse(p.GetUserId())
	if err != nil {
		return models.ProfileDeletion{}, fmt.Errorf("profile.deleted: user_id: %w", err)
	}

	d := models.ProfileDeletion{
		UserID:     user,
		ChannelIDs: make([]uuid.UUID, 0, len(p.GetChannelIds())),
		OccurredAt: occurredAt(msg, p.GetOccurredAt()),
	}
	for _, raw := range p.GetChannelIds() {
		id, err := uuid.Parse(raw)
		if err != nil {
			return models.ProfileDeletion{}, fmt.Errorf("profile.deleted: channel_ids: %w", err)
		}
		d.ChannelIDs = append(d.ChannelIDs, id)
	}

	return d, nil
}

// Run implements platform.Module: the outbox relay, the sweep that enforces
// the retention windows, and the reconciliation that reports counter drift.
func (m *Module) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return m.outbox.Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
			DSN:           m.deps.DSN,
			Logger:        m.logger,
			MeterProvider: m.deps.Telemetry.Meter,
		}).Run(ctx)
	})

	g.Go(func() error {
		every(ctx, m.config.Sweep.Interval, time.Hour, m.sweep)
		return nil
	})

	g.Go(func() error {
		every(ctx, m.config.Reconcile.Interval, 15*time.Minute, m.reconcile)
		return nil
	})

	return g.Wait()
}

// every runs fn each interval, or fallback when interval is unset, until ctx
// ends.
func every(ctx context.Context, interval, fallback time.Duration, fn func(context.Context)) {
	if interval <= 0 {
		interval = fallback
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn(ctx)
		}
	}
}

func (m *Module) sweep(ctx context.Context) {
	r := services.Retention{
		History: m.config.History.Retention,
		Dedupe:  m.config.Dedupe.Retention,
		Batch:   m.config.Sweep.Batch,
	}
	if r.History <= 0 {
		r.History = 90 * 24 * time.Hour
	}
	if r.Dedupe <= 0 {
		r.Dedupe = 30 * 24 * time.Hour
	}
	if r.Batch <= 0 {
		r.Batch = 10000
	}

	if _, err := m.store.Sweep(ctx, time.Now(), r); err != nil && ctx.Err() == nil {
		m.logger.ErrorContext(ctx, "engagement sweep failed", "error", err)
	}
}

func (m *Module) reconcile(ctx context.Context) {
	d, err := m.store.Reconcile(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.logger.ErrorContext(ctx, "engagement reconciliation failed", "error", err)
		}
		return
	}

	for counter, n := range map[string]int64{
		"likes": d.Likes, "dislikes": d.Dislikes, "subscribers": d.Subscribers,
	} {
		engagement.CounterDrift.Record(
			ctx,
			n,
			metric.WithAttributes(attribute.String("counter", counter)),
		)
		if n != 0 {
			m.logger.WarnContext(ctx, "engagement counter drift", "counter", counter, "drift", n)
		}
	}
}

// Port is the local adapter other modules call engagement through.
func (m *Module) Port() engagementcontract.Port {
	return NewPort(m.store, m.store, PortOptions{
		DefaultPage: m.config.Subscribers.DefaultPage,
		MaxPage:     m.config.Subscribers.MaxPage,
	})
}
