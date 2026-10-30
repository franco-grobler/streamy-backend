// Package module presents playback to the binary that runs it.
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

	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/api"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	"github.com/franco-grobler/streamy-backend/internal/playback/services"
	playbackmigrations "github.com/franco-grobler/streamy-backend/migrations/playback"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// Schema is the module's catalogue name and database schema.
const Schema = "playback"

// Ports are the ports playback consumes. playback.md names video and
// transcode; engagement is listed against playback in
// inter-module-communication.md, but nothing playback serves needs it.
type Ports struct {
	Video     videocontract.Port
	Transcode transcodecontract.Port
}

// Module is the playback module.
type Module struct {
	deps      platform.Deps
	logger    *slog.Logger
	outbox    *outbox.Outbox
	store     *services.Store
	catalogue *services.Catalogue
	recorder  *services.Recorder
	handler   api.Handler
}

var _ platform.Module = (*Module)(nil)

// New builds the module. playback provides no port.
func New(config playback.Config, deps platform.Deps, ports Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	playback.InitTelemetry(deps.Telemetry)

	config.ApplyDefaults()
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if deps.DB == nil || deps.Bus == nil || deps.Blob == nil {
		return nil, errors.New("playback: a database, a bus and object storage are required")
	}
	if ports.Video == nil || ports.Transcode == nil {
		return nil, errors.New("playback: the video and transcode ports are required")
	}

	logger := deps.Logger
	if logger == nil {
		logger = playback.Logger
	}

	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	metrics := services.NewMetrics()
	store := services.NewStore(deps.DB, ob)
	catalogue := services.NewCatalogue(
		config,
		ports.Video,
		ports.Transcode,
		deps.Blob,
		metrics,
		time.Now,
	)
	live, err := liveSessions(config, deps)
	if err != nil {
		return nil, err
	}
	recorder := services.NewRecorder(config, store, live, metrics, logger, time.Now)

	return &Module{
		deps:      deps,
		logger:    logger,
		outbox:    ob,
		store:     store,
		catalogue: catalogue,
		recorder:  recorder,
		handler:   api.NewService(config, catalogue, recorder, store, deps.Blob, metrics),
	}, nil
}

// liveSessions is the live session store sessions.store selects.
func liveSessions(config playback.Config, deps platform.Deps) (models.LiveSessions, error) {
	opts := services.LiveOptionsFor(config)
	if config.Sessions.Store != playback.StoreValkey {
		return services.NewMemorySessions(opts), nil
	}
	if deps.Valkey == nil {
		return nil, errors.New("playback: sessions.store is valkey, but no Valkey is configured")
	}

	return services.NewValkeySessions(deps.Valkey, services.DefaultLivePrefix, opts), nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return Schema }

// Migrations are playback's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: Schema, FS: playbackmigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Mount(mux, m.handler, m.deps.Auth)
}

// Consumer names, which distinguish this module's reactions in
// processed_events.
const (
	consumerJobCompleted = "playback.job-completed"
	consumerUpdated      = "playback.video-updated"
	consumerVisibility   = "playback.visibility-changed"
	consumerDeleted      = "playback.video-deleted"
	consumerProfile      = "playback.profile-deleted"
)

// Subscribe implements platform.Module.
func (m *Module) Subscribe() error {
	subs := []struct {
		subject string
		handler bus.Handler
	}{
		{
			transcodecontract.SubjectJobCompleted,
			outbox.On(m.outbox, m.deps.DB, consumerJobCompleted, m.onJobCompleted),
		},
		{
			videocontract.SubjectUpdated,
			outbox.On(m.outbox, m.deps.DB, consumerUpdated, m.onVideoUpdated),
		},
		{
			videocontract.SubjectVisibilityChanged,
			outbox.On(m.outbox, m.deps.DB, consumerVisibility, m.onVisibility),
		},
		{
			videocontract.SubjectDeleted,
			outbox.On(m.outbox, m.deps.DB, consumerDeleted, m.onVideoDeleted),
		},
		{
			userscontract.SubjectProfileDeleted,
			outbox.On(m.outbox, m.deps.DB, consumerProfile, m.onProfileDeleted),
		},
	}
	for _, s := range subs {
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

// onJobCompleted invalidates the rendition set, so the next manifest is
// built from the new one.
func (m *Module) onJobCompleted(
	_ context.Context, _ *sql.Tx, _ bus.Message, ev *transcodecontract.TranscodeJobCompleted,
) error {
	id, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}
	m.catalogue.Invalidate(id)

	return nil
}

func (m *Module) onVideoUpdated(
	_ context.Context,
	_ *sql.Tx,
	_ bus.Message,
	ev *videocontract.VideoUpdated,
) error {
	id, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}
	m.catalogue.InvalidateVideo(id)

	return nil
}

// onVisibility invalidates the metadata, and ends sessions of a video that
// can no longer be watched by everyone. Access is checked on every manifest
// request anyway; ending the sessions stops their heartbeats counting. An
// older change than one already applied is ignored.
func (m *Module) onVisibility(
	ctx context.Context, tx *sql.Tx, _ bus.Message, ev *videocontract.VideoVisibilityChanged,
) error {
	id, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}

	applied, err := m.store.ApplyVisibility(ctx, tx, id, ev.GetOccurredAt().AsTime())
	if err != nil || !applied {
		return err
	}
	m.catalogue.InvalidateVideo(id)

	if ev.GetCurrent() == videocontract.Visibility_VISIBILITY_PRIVATE {
		if err := m.recorder.EndVideo(ctx, id); err != nil {
			return err
		}
		return m.store.EndVideoSessions(ctx, tx, id)
	}

	return nil
}

// onVideoDeleted refuses further playback and removes every row about the
// video.
func (m *Module) onVideoDeleted(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	ev *videocontract.VideoDeleted,
) error {
	id, err := parseID("video_id", ev.GetVideoId())
	if err != nil {
		return err
	}

	m.catalogue.Invalidate(id)
	if err := m.recorder.ForgetVideo(ctx, id); err != nil {
		return err
	}

	return m.store.DeleteVideo(ctx, tx, id)
}

// onProfileDeleted removes a deleted user's sessions, resume positions and
// view records. playback.md does not list the event, but playback holds
// rows per viewer.
func (m *Module) onProfileDeleted(
	ctx context.Context, tx *sql.Tx, _ bus.Message, ev *userscontract.UsersProfileDeleted,
) error {
	id, err := parseID("user_id", ev.GetUserId())
	if err != nil {
		return err
	}

	if err := m.recorder.ForgetViewer(ctx, id); err != nil {
		return err
	}

	return m.store.DeleteViewer(ctx, tx, id)
}

// Run implements platform.Module: the outbox relay and the heartbeat
// recorder, which flushes what it holds when ctx ends.
func (m *Module) Run(ctx context.Context) error {
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		return m.outbox.Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
			DSN:           m.deps.DSN,
			Logger:        m.logger,
			MeterProvider: m.deps.Telemetry.Meter,
		}).Run(ctx)
	})
	group.Go(func() error { return m.recorder.Run(ctx) })

	return group.Wait()
}
