// Package module presents transcode to the binary that runs it: the
// monolith, where its workers share a process with every request, or
// cmd/transcode on its own, scaled independently.
package module

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"uuid"

	"golang.org/x/sync/errgroup"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/api"
	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	"github.com/franco-grobler/streamy-backend/internal/transcode/services"
	transcodemigrations "github.com/franco-grobler/streamy-backend/migrations/transcode"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// Schema is the module's catalogue name and database schema.
const Schema = "transcode"

// Ports are the ports transcode consumes: none. Everything it needs arrives
// in an event or in object storage, which is what lets it scale on its own.
type Ports struct{}

// Module is the transcode module.
type Module struct {
	config  transcode.Config
	deps    platform.Deps
	logger  *slog.Logger
	outbox  *outbox.Outbox
	store   *services.Store
	pool    *services.Pool
	handler api.Handler
}

var _ platform.Module = (*Module)(nil)

// New builds the module.
func New(config transcode.Config, deps platform.Deps, _ Ports) (*Module, error) {
	// First, so every instrument below is taken from the module's own
	// providers.
	transcode.InitTelemetry(deps.Telemetry)

	config.ApplyDefaults()
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if deps.DB == nil || deps.Bus == nil || deps.Blob == nil {
		return nil, errors.New("transcode: a database, a bus and object storage are required")
	}

	logger := deps.Logger
	if logger == nil {
		logger = transcode.Logger
	}

	ob, err := outbox.New(Schema)
	if err != nil {
		return nil, err
	}

	store := services.NewStore(deps.DB, ob)
	pool := services.NewPool(
		config,
		store,
		store,
		store.DepthByProfile,
		deps.Blob,
		services.NewFFmpeg(config.Encoder),
		logger,
	)

	return &Module{
		config:  config,
		deps:    deps,
		logger:  logger,
		outbox:  ob,
		store:   store,
		pool:    pool,
		handler: api.NewService(config, store, deps.Blob, pool.Busy, pool.Wake),
	}, nil
}

// Name implements platform.Module.
func (m *Module) Name() string { return Schema }

// Migrations are transcode's schema migrations.
func Migrations() migrate.Module {
	return migrate.Module{Schema: Schema, FS: transcodemigrations.FS()}
}

// Register implements platform.Module.
func (m *Module) Register(mux *http.ServeMux) {
	api.Register(mux, m.handler, m.deps.Auth)
}

// Consumer names, which distinguish this module's reactions in
// processed_events.
const (
	consumerUpload  = "transcode.upload-completed"
	consumerDeleted = "transcode.video-deleted"
)

// Subscribe implements platform.Module.
func (m *Module) Subscribe() error {
	if err := m.deps.Bus.Subscribe(videocontract.SubjectUploadCompleted, Schema,
		outbox.On(m.outbox, m.deps.DB, consumerUpload, m.onUploadCompleted)); err != nil {
		return err
	}

	return m.deps.Bus.Subscribe(videocontract.SubjectDeleted, Schema,
		outbox.On(m.outbox, m.deps.DB, consumerDeleted, m.onVideoDeleted))
}

// onUploadCompleted enqueues a job. It is idempotent on video identifier: a
// redelivered message, or a second one for the same video, finds the
// existing job and does nothing.
func (m *Module) onUploadCompleted(
	ctx context.Context, tx *sql.Tx, msg bus.Message, ev *videocontract.VideoUploadCompleted,
) error {
	videoID, err := uuid.Parse(ev.GetVideoId())
	if err != nil {
		return bus.Permanent(fmt.Errorf("upload.completed: video_id: %w", err))
	}

	var channel *uuid.UUID
	if c, err := uuid.Parse(ev.GetChannelId()); err == nil {
		channel = &c
	}

	_, created, err := m.store.Enqueue(ctx, tx, models.NewJob{
		VideoID:     videoID,
		ChannelID:   channel,
		SourceKey:   ev.GetSourceObjectKey(),
		Profiles:    m.config.ProfileNames(),
		MaxAttempts: m.config.Workers.MaxAttempts,
		TraceHeader: msg.Header,
	})
	if errors.Is(err, models.ErrVideoDeleted) {
		// Delivery is unordered: the deletion overtook the upload.
		return nil
	}
	if err != nil {
		return err
	}
	if created {
		m.pool.Wake()
	}

	return nil
}

// onVideoDeleted removes the video's jobs; a worker holding one loses its
// lease on the next renewal. Its objects are purged by the sweep once no
// worker can still be writing them.
func (m *Module) onVideoDeleted(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	ev *videocontract.VideoDeleted,
) error {
	videoID, err := uuid.Parse(ev.GetVideoId())
	if err != nil {
		return bus.Permanent(fmt.Errorf("video.deleted: video_id: %w", err))
	}

	return m.store.DeleteVideo(ctx, tx, videoID)
}

// Run implements platform.Module: the outbox relay and the worker pool.
func (m *Module) Run(ctx context.Context) error {
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error {
		return m.outbox.Relay(m.deps.DB, m.deps.Bus, outbox.RelayOptions{
			DSN:           m.deps.DSN,
			Logger:        m.logger,
			MeterProvider: m.deps.Telemetry.Meter,
		}).Run(ctx)
	})
	group.Go(func() error { return m.pool.Run(ctx) })

	return group.Wait()
}

// Pool is the worker pool, for tests that drive it a job at a time.
func (m *Module) Pool() *services.Pool { return m.pool }

// Port is the local adapter other modules call transcode through.
func (m *Module) Port() contract.Port { return Port{jobs: m.store} }
