package services

import (
	"context"
	"errors"
	"math"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
)

// LiveOptions are the rules a live store applies, the same in every
// implementation.
type LiveOptions struct {
	// TTL is how long a session's live state outlives its last change.
	TTL time.Duration
	// ResumeInterval is how often a playing session's resume position is
	// owed a write.
	ResumeInterval time.Duration
	// CreditCap bounds the seconds one heartbeat can credit: twice the
	// heartbeat interval, so a late beat cannot claim an hour.
	CreditCap float64
}

// LiveOptionsFor derives the live store's rules from the module's
// configuration.
func LiveOptionsFor(c playback.Config) LiveOptions {
	return LiveOptions{
		TTL:            c.LiveTTL(),
		ResumeInterval: c.Sessions.ResumeInterval,
		CreditCap:      2 * float64(c.Heartbeat.IntervalSeconds),
	}
}

// us is t in Unix microseconds, the resolution live state keeps time at;
// the zero time is 0. Microseconds since the epoch stay below 2^53, so they
// are exact in a Lua number too.
func us(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}

	return t.UnixMicro()
}

// fromUS is the inverse of us.
func fromUS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}

	return time.UnixMicro(v).UTC()
}

// micro truncates t to the resolution live state keeps.
func micro(t time.Time) time.Time { return fromUS(us(t)) }

// applyBeat is playback.md's crediting rule, as the memory store applies it;
// the Valkey store's heartbeat script is the same rule, operation for
// operation, so both credit identical seconds. Credit playing time only
// where the heartbeats agree that the video played: neither paused nor
// buffering at either end, the position moved forward, and by no more than
// the wall clock allows. A seek forward credits the time that passed, not
// the distance jumped.
func applyBeat(s *models.LiveSession, b models.Beat, creditCap float64) models.BeatResult {
	now := us(b.Now)
	last := us(s.Last)
	rate := b.Rate
	if rate <= 0 {
		rate = 1
	}

	// Replicas' clocks differ slightly: time never runs backwards for a
	// session.
	elapsed := math.Max(0, float64(now-last)/1e6)
	playing := !b.Paused && !b.Buffering
	if playing && s.Playing {
		if moved := b.Position - s.Record.Position; moved > 0 {
			s.Record.Watched += math.Min(math.Min(elapsed, moved/rate), creditCap)
		}
	}
	if b.Buffering {
		s.Record.Buffering += math.Min(elapsed, creditCap)
	}

	res := models.BeatResult{VideoID: s.Record.VideoID, ViewerID: s.Record.ViewerID}
	res.Switched = s.Quality != "" && b.Quality != "" && b.Quality != s.Quality
	if b.Quality != "" {
		s.Quality = b.Quality
	}

	at := micro(b.Now)
	s.Playing = playing
	if now >= last {
		s.Last = at
	}
	s.Record.Position = b.Position
	s.Record.LastHeartbeatAt = &at
	s.Dirty = true
	if s.Record.ViewerID != nil {
		s.ResumeDirty, s.PositionTime = true, at
	}
	if !s.Record.ViewRecorded && s.Record.Watched >= s.Record.Threshold {
		s.Record.ViewRecorded = true
		s.ViewPending, s.ViewAt = true, at
		res.ViewCrossed = true
	}

	return res
}

// endSession marks s ended at now, owed a write, and owes a signed-in
// viewer's resume position.
func endSession(s *models.LiveSession, now time.Time) {
	at := micro(now)
	s.Record.EndedAt = &at
	s.Dirty = true
	if s.Record.ViewerID != nil {
		s.ResumeDirty = true
		if s.PositionTime.IsZero() {
			s.PositionTime = at
		}
	}
}

// claimSession takes what a flush owes s as of now, clearing it from s.
// requeue is when s must be claimed again for a resume position that is not
// yet due, or zero.
func claimSession(
	s *models.LiveSession,
	now time.Time,
	interval time.Duration,
) (models.Claim, bool, time.Time) {
	c := models.Claim{State: *s}
	var requeue time.Time
	if s.Dirty {
		c.Session, s.Dirty = true, false
	}
	if s.ViewPending {
		c.View, s.ViewPending = true, false
	}
	if s.Record.ViewerID != nil && s.ResumeDirty {
		if s.Record.EndedAt != nil || us(now)-us(s.ResumeAt) >= interval.Microseconds() {
			c.Resume = true
			s.ResumeDirty, s.ResumeAt = false, micro(now)
		} else {
			requeue = fromUS(us(s.ResumeAt) + interval.Microseconds())
		}
	}

	return c, c.Session || c.View || c.Resume, requeue
}

// instrumented records a span and the latency of every call to a live store,
// by operation and outcome.
type instrumented struct {
	next    models.LiveSessions
	store   string
	metrics *Metrics
}

// Instrument wraps a live store with spans and the
// streamy.playback.live.duration histogram. store names it in both.
func Instrument(next models.LiveSessions, store string, metrics *Metrics) models.LiveSessions {
	return &instrumented{next: next, store: store, metrics: metrics}
}

var _ models.LiveSessions = (*instrumented)(nil)

func (i *instrumented) start(ctx context.Context, op string) (context.Context, func(error)) {
	begin := time.Now()
	ctx, span := playback.Tracer.Start(ctx, "playback.live."+op, trace.WithAttributes(
		attribute.String("playback.live.store", i.store)))

	return ctx, func(err error) {
		outcome := outcomeOf(err)
		if outcome == "error" {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.SetAttributes(attribute.String("playback.live.outcome", outcome))
		span.End()
		elapsed := time.Since(begin)
		recordLiveTiming(ctx, i.store, elapsed)
		i.metrics.LiveDuration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(
			attribute.String("store", i.store), attribute.String("op", op),
			attribute.String("outcome", outcome)))
	}
}

// outcomeOf names an error from a live store; the expected refusals are
// outcomes, not failures.
func outcomeOf(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, models.ErrNotLive):
		return "not_live"
	case errors.Is(err, models.ErrEnded):
		return "ended"
	case errors.Is(err, models.ErrNotFound):
		return "not_found"
	default:
		return "error"
	}
}

func (i *instrumented) Open(ctx context.Context, s models.LiveSession) (err error) {
	ctx, done := i.start(ctx, "open")
	defer func() { done(err) }()

	return i.next.Open(ctx, s)
}

func (i *instrumented) Seed(ctx context.Context, s models.LiveSession) (_ bool, err error) {
	ctx, done := i.start(ctx, "seed")
	defer func() { done(err) }()

	return i.next.Seed(ctx, s)
}

func (i *instrumented) Heartbeat(
	ctx context.Context, id uuid.UUID, b models.Beat,
) (_ models.BeatResult, err error) {
	ctx, done := i.start(ctx, "heartbeat")
	defer func() { done(err) }()

	return i.next.Heartbeat(ctx, id, b)
}

func (i *instrumented) End(
	ctx context.Context,
	id uuid.UUID,
	now time.Time,
) (_ models.Claim, err error) {
	ctx, done := i.start(ctx, "end")
	defer func() { done(err) }()

	return i.next.End(ctx, id, now)
}

func (i *instrumented) Claim(
	ctx context.Context,
	now time.Time,
	limit int,
) (_ []models.Claim, err error) {
	ctx, done := i.start(ctx, "claim")
	defer func() { done(err) }()

	return i.next.Claim(ctx, now, limit)
}

func (i *instrumented) Restore(
	ctx context.Context,
	claims []models.Claim,
	now time.Time,
) (err error) {
	ctx, done := i.start(ctx, "restore")
	defer func() { done(err) }()

	return i.next.Restore(ctx, claims, now)
}

func (i *instrumented) Sweep(
	ctx context.Context, now, cutoff time.Time, limit int,
) (_ []models.SessionRecord, err error) {
	ctx, done := i.start(ctx, "sweep")
	defer func() { done(err) }()

	return i.next.Sweep(ctx, now, cutoff, limit)
}

func (i *instrumented) EndVideo(
	ctx context.Context, videoID uuid.UUID, now time.Time,
) (_ []models.SessionRecord, err error) {
	ctx, done := i.start(ctx, "end_video")
	defer func() { done(err) }()

	return i.next.EndVideo(ctx, videoID, now)
}

func (i *instrumented) ForgetVideo(ctx context.Context, videoID uuid.UUID) (_ int, err error) {
	ctx, done := i.start(ctx, "forget_video")
	defer func() { done(err) }()

	return i.next.ForgetVideo(ctx, videoID)
}

func (i *instrumented) ForgetViewer(ctx context.Context, viewerID uuid.UUID) (_ int, err error) {
	ctx, done := i.start(ctx, "forget_viewer")
	defer func() { done(err) }()

	return i.next.ForgetViewer(ctx, viewerID)
}
