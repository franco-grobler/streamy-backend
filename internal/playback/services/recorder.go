package services

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
)

// shutdownFlushTimeout bounds the final flush when the module stops.
const shutdownFlushTimeout = 10 * time.Second

// NewSession describes a session being opened.
type NewSession struct {
	VideoID   uuid.UUID
	ChannelID *uuid.UUID
	ViewerID  *uuid.UUID
	ClientID  string
	Device    contract.Device
	Start     float64
	// Duration of the video, when known, which shortens the view threshold
	// for a short video.
	Duration float64
}

// Sample is one heartbeat as the player reported it.
type Sample struct {
	Position  float64
	Rate      float32
	Quality   string
	Buffering bool
	Paused    bool
	Dropped   int32
}

// sweepBatch bounds the sessions one sweep script ends.
const sweepBatch = 500

// Recorder tracks sessions and buffers their writes. A session's live state
// is in a models.LiveSessions store shared by every replica, so whichever
// replica a heartbeat reaches applies it to the same state, atomically. A
// heartbeat writes nothing to the database: it updates the live store, and
// appends the heartbeat to this replica's buffer. Flush writes the buffer,
// and the sessions it claims from the live store, once per window. That is
// what keeps the platform's most frequent request cheap, and analytics off
// the critical path of watching a video.
type Recorder struct {
	config  playback.Config
	store   models.Store
	live    models.LiveSessions
	metrics *Metrics
	logger  *slog.Logger
	now     func() time.Time

	mu sync.Mutex
	// heartbeats and started are facts about one request each, so each
	// replica buffers its own; no other replica needs them.
	heartbeats []*contract.Heartbeat
	started    []*contract.PlaybackSessionStarted
	// ended holds sessions End claimed, for the flush that follows.
	ended []models.Claim
	full  chan struct{}

	// flushing serialises this replica's flushes, and its removals against
	// them.
	flushing sync.Mutex
}

// NewRecorder builds a recorder over store, keeping live state in live, or
// in a store in memory when live is nil.
func NewRecorder(config playback.Config, store models.Store, live models.LiveSessions,
	metrics *Metrics, logger *slog.Logger, now func() time.Time,
) *Recorder {
	if logger == nil {
		logger = slog.Default()
	}
	if now == nil {
		now = time.Now
	}
	name := playback.StoreValkey
	if live == nil {
		live = NewMemorySessions(LiveOptionsFor(config))
	}
	if _, ok := live.(*MemorySessions); ok {
		name = playback.StoreMemory
	}

	return &Recorder{
		config: config, store: store, live: Instrument(live, name, metrics), metrics: metrics,
		logger: logger, now: now, full: make(chan struct{}, 1),
	}
}

// Open starts a session and buffers session.started. The session is written
// to the database by the next flush.
func (r *Recorder) Open(ctx context.Context, n NewSession) (models.SessionRecord, error) {
	now := micro(r.now())
	threshold := r.config.Views.ThresholdSeconds
	if n.Duration > 0 {
		threshold = math.Min(threshold, n.Duration)
	}

	s := models.LiveSession{
		Record: models.SessionRecord{
			ID: uuid.NewV7(), VideoID: n.VideoID, ChannelID: n.ChannelID, ViewerID: n.ViewerID,
			ClientID: n.ClientID, Device: DeviceName(n.Device), StartedAt: now, Position: n.Start,
			Threshold: threshold,
		},
		// A player opens a session as it starts playing.
		Playing:  true,
		Last:     now,
		ResumeAt: now,
		Dirty:    true,
	}
	if err := r.live.Open(ctx, s); err != nil {
		return models.SessionRecord{}, err
	}
	r.metrics.SessionsActive.Add(ctx, 1)

	ev := &contract.PlaybackSessionStarted{
		SessionId: s.Record.ID.String(), VideoId: n.VideoID.String(), ClientId: n.ClientID,
		Device: n.Device, OccurredAt: timestamppb.New(now),
	}
	if n.ViewerID != nil {
		ev.ViewerId, ev.ClientId = n.ViewerID.String(), ""
	}
	r.mu.Lock()
	r.started = append(r.started, ev)
	r.mu.Unlock()

	return s.Record, nil
}

// seed loads a session the live store does not hold from the database, and
// adds it unless another replica already has. Its state since the last
// flush is gone with the store that held it; what was written is kept.
func (r *Recorder) seed(ctx context.Context, id uuid.UUID, now time.Time) error {
	rec, err := r.store.Session(ctx, id)
	if err != nil {
		if errors.Is(err, models.ErrNotFound) {
			r.metrics.LiveSeeds.Add(
				ctx,
				1,
				metric.WithAttributes(attribute.String("result", "missing")),
			)
		}

		return err
	}

	// ResumeAt is when the session was seeded: its resume position was
	// written no later than that.
	s := models.LiveSession{Record: *rec, Last: now, ResumeAt: now}
	if rec.LastHeartbeatAt != nil {
		s.Last = micro(*rec.LastHeartbeatAt)
	}
	seeded, err := r.live.Seed(ctx, s)
	if err != nil {
		return err
	}

	result := "seeded"
	switch {
	case rec.EndedAt != nil:
		result = "ended"
	case !seeded:
		result = "raced"
	}
	r.metrics.LiveSeeds.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))

	return nil
}

// withSeed runs op, and once more after seeding the session when the live
// store did not hold it.
func withSeed[T any](ctx context.Context, r *Recorder, id uuid.UUID, now time.Time,
	op func() (T, error),
) (T, error) {
	v, err := op()
	if !errors.Is(err, models.ErrNotLive) {
		return v, err
	}
	if err := r.seed(ctx, id, now); err != nil {
		var zero T
		return zero, err
	}
	v, err = op()
	if errors.Is(err, models.ErrNotLive) {
		// Expired again in between: as good as gone.
		err = models.ErrNotFound
	}

	return v, err
}

// Heartbeat applies one sample to its session and buffers it for
// publishing. It writes nothing to the database.
func (r *Recorder) Heartbeat(ctx context.Context, id uuid.UUID, sample Sample) error {
	now := micro(r.now())
	rate := sample.Rate
	if rate <= 0 {
		rate = 1
	}
	beat := models.Beat{
		Now: now, Position: sample.Position, Rate: float64(rate), Quality: sample.Quality,
		Buffering: sample.Buffering, Paused: sample.Paused,
	}

	res, err := withSeed(ctx, r, id, now, func() (models.BeatResult, error) {
		return r.live.Heartbeat(ctx, id, beat)
	})
	if err != nil {
		return err
	}

	kind := "anonymous"
	if res.ViewerID != nil {
		kind = "signed_in"
	}
	r.metrics.Heartbeats.Add(ctx, 1, metric.WithAttributes(attribute.String("session.type", kind)))
	if res.Switched {
		r.metrics.QualitySwitches.Add(ctx, 1)
	}

	hb := &contract.Heartbeat{
		SessionId:       id.String(),
		VideoId:         res.VideoID.String(),
		PositionSeconds: sample.Position,
		PlaybackRate:    rate,
		Quality:         sample.Quality,
		Buffering:       sample.Buffering,
		Paused:          sample.Paused,
		DroppedFrames:   sample.Dropped,
		RecordedAt:      timestamppb.New(now),
	}

	r.mu.Lock()
	r.heartbeats = append(r.heartbeats, hb)
	full := len(r.heartbeats) >= r.config.Heartbeat.MaxBatch
	r.mu.Unlock()

	if full {
		r.signalFull()
	}

	return nil
}

func (r *Recorder) signalFull() {
	select {
	case r.full <- struct{}{}:
	default:
	}
}

// End closes a session and flushes, so its final state, heartbeats and
// resume position are normally written before the response; when that
// write fails, the next flush retries it. Ending claims the
// session atomically with marking it ended, so no flush on another replica
// can write it from under this one with an older state.
func (r *Recorder) End(ctx context.Context, id uuid.UUID) error {
	now := micro(r.now())
	c, err := withSeed(ctx, r, id, now, func() (models.Claim, error) {
		return r.live.End(ctx, id, now)
	})
	if err != nil {
		return err
	}
	r.closed(ctx, c.State.Record)

	r.mu.Lock()
	r.ended = append(r.ended, c)
	r.mu.Unlock()

	// The session is ended once the live store says so, atomically and for
	// every replica; the flush only makes it durable sooner. A flush that
	// fails keeps what it owed for the next one, so failing the request here
	// would report an end that happened as one that did not, and a client
	// that retried would be told the session is gone.
	if err := r.Flush(ctx); err != nil {
		r.logger.WarnContext(ctx, "session ended; its write waits for the next flush",
			"session", id.String(), "error", err)
	}

	return nil
}

// closed accounts for a session this replica ended. Ending is atomic in the
// live store, so exactly one replica accounts for each session.
func (r *Recorder) closed(ctx context.Context, rec models.SessionRecord) {
	r.metrics.SessionsActive.Add(ctx, -1)
	if rec.EndedAt == nil {
		return
	}
	if length := rec.EndedAt.Sub(rec.StartedAt).Seconds(); length > 0 {
		r.metrics.RebufferRatio.Record(ctx, math.Min(1, rec.Buffering/length))
	}
}

// Flush writes everything owed: the sessions it claims from the live store,
// with their resume positions and views, and this replica's buffered
// session.started and heartbeats, several per message, in one transaction.
// A failed write is kept for the next flush: the claims go back to the live
// store, where any replica's flush can take them, and the buffers back here.
func (r *Recorder) Flush(ctx context.Context) error {
	r.flushing.Lock()
	defer r.flushing.Unlock()

	now := r.now()
	limit := r.config.Heartbeat.MaxBatch
	claimed, err := r.live.Claim(ctx, now, limit)
	if err != nil {
		return err
	}
	r.metrics.LiveClaims.Record(ctx, int64(len(claimed)))
	if len(claimed) >= limit {
		// More may be due: flush again without waiting out the window.
		r.signalFull()
	}

	r.mu.Lock()
	heartbeats, started, claims := r.heartbeats, r.started, append(r.ended, claimed...)
	r.heartbeats, r.started, r.ended = nil, nil, nil
	r.mu.Unlock()

	batch := models.Batch{Heartbeats: heartbeats, Started: started}
	for _, c := range claims {
		rec := c.State.Record
		if c.Session {
			batch.Sessions = append(batch.Sessions, rec)
		}
		if c.View {
			batch.Views = append(batch.Views, models.View{Session: rec, At: c.State.ViewAt})
		}
		if c.Resume && rec.ViewerID != nil {
			batch.Positions = append(batch.Positions, models.ResumePosition{
				ViewerID: *rec.ViewerID, VideoID: rec.VideoID, Position: rec.Position,
				UpdatedAt: c.State.PositionTime,
			})
		}
	}
	if batch.Empty() {
		return nil
	}

	sizes, err := r.store.Write(ctx, batch, limit, r.config.Views.DedupeWindow)
	if err != nil {
		r.mu.Lock()
		r.heartbeats = append(heartbeats, r.heartbeats...)
		r.started = append(started, r.started...)
		r.mu.Unlock()
		if restoreErr := r.live.Restore(
			context.WithoutCancel(ctx),
			claims,
			now,
		); restoreErr != nil {
			err = errors.Join(err, restoreErr)
		}

		return err
	}

	for _, n := range sizes {
		r.metrics.BatchSize.Record(ctx, int64(n))
	}

	return nil
}

// Sweep closes sessions silent for longer than the timeout: in the live
// store, whichever replica opened them, and in the database those whose live
// state is gone.
func (r *Recorder) Sweep(ctx context.Context) error {
	now := r.now()
	cutoff := now.Add(-r.config.Sessions.Timeout)
	for {
		ended, err := r.live.Sweep(ctx, now, cutoff, sweepBatch)
		if err != nil {
			return err
		}
		for _, rec := range ended {
			r.closed(ctx, rec)
		}
		if len(ended) < sweepBatch {
			break
		}
	}

	if err := r.Flush(ctx); err != nil {
		return err
	}

	_, err := r.store.CloseSilent(ctx, cutoff)

	return err
}

// EndVideo ends the open sessions of a video, when it becomes private or is
// deleted. The next flush writes them.
func (r *Recorder) EndVideo(ctx context.Context, videoID uuid.UUID) error {
	ended, err := r.live.EndVideo(ctx, videoID, r.now())
	if err != nil {
		return err
	}
	for _, rec := range ended {
		r.closed(ctx, rec)
	}

	return nil
}

// ForgetVideo drops the live state of a video's sessions, whose rows are
// being deleted, so no flush writes them back.
func (r *Recorder) ForgetVideo(ctx context.Context, videoID uuid.UUID) error {
	return r.forget(ctx, func() (int, error) { return r.live.ForgetVideo(ctx, videoID) })
}

// ForgetViewer drops the live state of a viewer's sessions, whose rows are
// being deleted, so no flush writes them back.
func (r *Recorder) ForgetViewer(ctx context.Context, viewerID uuid.UUID) error {
	return r.forget(ctx, func() (int, error) { return r.live.ForgetViewer(ctx, viewerID) })
}

func (r *Recorder) forget(ctx context.Context, op func() (int, error)) error {
	// Not while this replica is between claiming and writing.
	r.flushing.Lock()
	defer r.flushing.Unlock()

	open, err := op()
	if err != nil {
		return err
	}
	r.metrics.SessionsActive.Add(ctx, -int64(open))

	return nil
}

// Run flushes once per window, or as soon as the buffer is full, sweeps
// silent sessions, and flushes what is left when ctx ends.
func (r *Recorder) Run(ctx context.Context) error {
	flush := time.NewTicker(r.config.Heartbeat.FlushInterval)
	defer flush.Stop()
	sweep := time.NewTicker(r.config.Sessions.SweepInterval)
	defer sweep.Stop()

	for {
		var err error
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownFlushTimeout)
			defer cancel()

			return r.Flush(final)
		case <-flush.C:
			err = r.Flush(ctx)
		case <-r.full:
			err = r.Flush(ctx)
		case <-sweep.C:
			err = r.Sweep(ctx)
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			r.logger.Error("playback: flush", "error", err)
		}
	}
}

// DeviceName is how a device is stored.
func DeviceName(d contract.Device) string {
	switch d {
	case contract.Device_DEVICE_WEB:
		return "web"
	case contract.Device_DEVICE_MOBILE:
		return "mobile"
	case contract.Device_DEVICE_TABLET:
		return "tablet"
	case contract.Device_DEVICE_TV:
		return "tv"
	default:
		return "other"
	}
}

// ParseDevice is the inverse of DeviceName.
func ParseDevice(name string) contract.Device {
	switch name {
	case "web":
		return contract.Device_DEVICE_WEB
	case "mobile":
		return contract.Device_DEVICE_MOBILE
	case "tablet":
		return contract.Device_DEVICE_TABLET
	case "tv":
		return contract.Device_DEVICE_TV
	case "other":
		return contract.Device_DEVICE_OTHER
	default:
		return contract.Device_DEVICE_UNSPECIFIED
	}
}
