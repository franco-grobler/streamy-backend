package services

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	"github.com/franco-grobler/streamy-backend/pkg/cache/valkeytest"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
)

type recorderFixture struct {
	rec   *Recorder
	live  models.LiveSessions
	store *memoryStore
	clock *clock
}

// liveStore makes an empty live store for one test.
type liveStore func(t *testing.T) models.LiveSessions

// liveStores are both implementations; the Valkey one skips without
// STREAMY_TEST_VALKEY_ADDR.
var liveStores = map[string]liveStore{
	playback.StoreMemory: func(*testing.T) models.LiveSessions {
		return NewMemorySessions(LiveOptionsFor(testConfig()))
	},
	playback.StoreValkey: func(t *testing.T) models.LiveSessions {
		t.Helper()
		client := valkeytest.New(t, 0)

		return NewValkeySessions(client, valkeytest.Prefix(t, client), LiveOptionsFor(testConfig()))
	},
}

// eachLive runs fn once per live store implementation.
func eachLive(t *testing.T, fn func(t *testing.T, newLive liveStore)) {
	t.Helper()
	for _, name := range []string{playback.StoreMemory, playback.StoreValkey} {
		t.Run(name, func(t *testing.T) { fn(t, liveStores[name]) })
	}
}

func newRecorderFixture(t *testing.T, newLive liveStore) *recorderFixture {
	t.Helper()
	f := &recorderFixture{store: newMemoryStore(), clock: newClock(), live: newLive(t)}
	f.rec = NewRecorder(testConfig(), f.store, f.live, NewMetrics(), nil, f.clock.now)

	return f
}

// open opens a session, failing the test on error.
func (f *recorderFixture) open(t *testing.T, n NewSession) models.SessionRecord {
	t.Helper()
	rec, err := f.rec.Open(context.Background(), n)
	require.NoError(t, err)

	return rec
}

// play reports a playing heartbeat every 10 seconds of wall clock for n
// beats.
func (f *recorderFixture) play(t *testing.T, id uuid.UUID, from float64, n int) float64 {
	t.Helper()
	pos := from
	for range n {
		f.clock.advance(10 * time.Second)
		pos += 10
		require.NoError(
			t,
			f.rec.Heartbeat(context.Background(), id, Sample{Position: pos, Quality: "720p"}),
		)
	}

	return pos
}

func TestAViewIsCountedOnceAtThirtySecondsOfPlayback(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		viewer := uuid.NewV7()
		s := f.open(t, NewSession{
			VideoID: uuid.NewV7(), ViewerID: &viewer, Duration: 600,
			Device: contract.Device_DEVICE_WEB,
		})
		assert.InDelta(t, 30, s.Threshold, 0)
		assert.Equal(t, "web", s.Device)

		f.play(t, s.ID, 0, 2)
		require.NoError(t, f.rec.Flush(ctx))
		assert.Empty(t, f.store.all().Views, "20 seconds is not a view")

		f.play(t, s.ID, 20, 5)
		require.NoError(t, f.rec.Flush(ctx))
		views := f.store.all().Views
		require.Len(t, views, 1, "the threshold is crossed once")
		assert.Equal(t, s.ID, views[0].Session.ID)
		assert.True(t, views[0].Session.ViewRecorded)
		assert.Equal(t, f.clock.t.Add(-40*time.Second), views[0].At, "at the beat that crossed it")
	})
}

func TestAShortVideoIsAViewWhenWatchedWhole(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		s := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c1", Duration: 12})
		assert.InDelta(t, 12, s.Threshold, 0)

		f.play(t, s.ID, 0, 2)
		require.NoError(t, f.rec.Flush(context.Background()))
		assert.Len(t, f.store.all().Views, 1)
	})
}

func TestPausedBufferingAndSeekingAreNotPlayback(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		s := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c1", Duration: 600})

		// Paused for a long while, the position does not move.
		for range 10 {
			f.clock.advance(10 * time.Second)
			require.NoError(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 0, Paused: true}))
		}
		// Buffering, and a seek far forward.
		f.clock.advance(10 * time.Second)
		require.NoError(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 5, Buffering: true}))
		f.clock.advance(10 * time.Second)
		require.NoError(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 500}))
		f.clock.advance(2 * time.Second)
		require.NoError(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 550}))

		require.NoError(t, f.rec.Flush(ctx))
		batch := f.store.all()
		assert.Empty(t, batch.Views)
		last := batch.Sessions[len(batch.Sessions)-1]
		assert.InDelta(t, 2, last.Watched, 0.001, "a seek credits the wall clock, not the distance")
		assert.InDelta(t, 10, last.Buffering, 0.001)
	})
}

func TestRateAndTheCreditCapBoundWatchTime(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		s := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c", Duration: 600})

		// At double speed, 20 seconds of video in 10 of wall clock is 10.
		f.clock.advance(10 * time.Second)
		require.NoError(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 20, Rate: 2}))
		// A beat an hour late credits at most twice the interval.
		f.clock.advance(time.Hour)
		require.NoError(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 4000}))
		// A clock behind the last beat, as another replica's may be, credits
		// nothing and does not wind the session back.
		f.clock.advance(-5 * time.Second)
		require.NoError(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 4005}))
		f.clock.advance(15 * time.Second)
		require.NoError(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 4015, Rate: -1}))

		require.NoError(t, f.rec.Flush(ctx))
		batch := f.store.all()
		last := batch.Sessions[len(batch.Sessions)-1]
		assert.InDelta(t, 10+20+0+10, last.Watched, 1e-9)
		assert.InDelta(t, 4015, last.Position, 0)
		assert.InDelta(
			t,
			1,
			batch.Heartbeats[3].GetPlaybackRate(),
			0,
			"a rate of zero or less is 1",
		)
	})
}

func TestHeartbeatsAreBatchedAndPublishedInMessages(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		a := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "a"})
		b := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "b"})

		f.play(t, a.ID, 0, 4)
		f.play(t, b.ID, 0, 3)
		assert.Empty(t, f.store.batches, "a heartbeat writes nothing")

		// The buffer reached MaxBatch, so the run loop has been signalled.
		select {
		case <-f.rec.full:
		default:
			t.Fatal("a full buffer signals an early flush")
		}

		require.NoError(t, f.rec.Flush(ctx))
		require.Len(t, f.store.batches, 1)
		batch := f.store.batches[0]
		assert.Len(t, batch.Heartbeats, 7)
		assert.Len(t, batch.Started, 2)
		assert.Len(t, batch.Sessions, 2)

		// Nothing new: nothing written.
		require.NoError(t, f.rec.Flush(ctx))
		assert.Len(t, f.store.batches, 1)
	})
}

func TestAFlushClaimsAtMostOneBatchAndAsksForAnother(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		for range 4 { // MaxBatch is 3.
			f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c"})
		}

		require.NoError(t, f.rec.Flush(ctx))
		assert.Len(t, f.store.all().Sessions, 3)
		select {
		case <-f.rec.full:
		default:
			t.Fatal("a full claim signals an early flush")
		}
		require.NoError(t, f.rec.Flush(ctx))
		assert.Len(t, f.store.all().Sessions, 4)
	})
}

func TestAFailedFlushIsRetried(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		viewer := uuid.NewV7()
		s := f.open(t, NewSession{VideoID: uuid.NewV7(), ViewerID: &viewer})
		f.play(t, s.ID, 0, 4)

		f.store.writeErr = errors.New("database down")
		require.Error(t, f.rec.Flush(ctx))
		f.play(t, s.ID, 40, 1)

		f.store.writeErr = nil
		f.clock.advance(2 * time.Hour) // The resume interval.
		require.NoError(t, f.rec.Flush(ctx))
		batch := f.store.all()
		assert.Len(t, batch.Heartbeats, 5, "nothing buffered is lost")
		assert.Len(t, batch.Started, 1)
		assert.Len(t, batch.Views, 1)
		assert.Len(t, batch.Positions, 1)
	})
}

func TestAResumePositionIsWrittenOnTheResumeInterval(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		viewer, video := uuid.NewV7(), uuid.NewV7()
		s := f.open(t, NewSession{VideoID: video, ViewerID: &viewer})
		f.play(t, s.ID, 0, 1)
		require.NoError(t, f.rec.Flush(ctx))
		assert.Empty(t, f.store.all().Positions, "not due yet")

		// Silent, but due: claimed again although no heartbeat dirtied it.
		f.clock.advance(time.Hour)
		require.NoError(t, f.rec.Flush(ctx))
		positions := f.store.all().Positions
		require.Len(t, positions, 1)
		assert.InDelta(t, 10, positions[0].Position, 0)
		assert.Equal(t, f.clock.t.Add(-time.Hour), positions[0].UpdatedAt)
	})
}

func TestEndWritesTheResumePositionAndRefusesLaterHeartbeats(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		viewer := uuid.NewV7()
		video := uuid.NewV7()
		s := f.open(t, NewSession{VideoID: video, ViewerID: &viewer})
		f.play(t, s.ID, 0, 2)

		// The resume interval has not elapsed, so a flush does not write it.
		require.NoError(t, f.rec.Flush(ctx))
		_, err := f.store.Position(ctx, viewer, video)
		require.ErrorIs(t, err, models.ErrNotFound)

		require.NoError(t, f.rec.End(ctx, s.ID))
		p, err := f.store.Position(ctx, viewer, video)
		require.NoError(t, err)
		assert.InDelta(t, 20, p.Position, 0)
		stored, err := f.store.Session(ctx, s.ID)
		require.NoError(t, err)
		assert.NotNil(t, stored.EndedAt, "the final state is written before End returns")

		assert.ErrorIs(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 30}), models.ErrEnded)
		assert.ErrorIs(t, f.rec.End(ctx, s.ID), models.ErrEnded)
		assert.ErrorIs(t, f.rec.Heartbeat(ctx, uuid.NewV7(), Sample{}), models.ErrNotFound)
		assert.ErrorIs(t, f.rec.End(ctx, uuid.NewV7()), models.ErrNotFound)
	})
}

func TestAFailedEndIsWrittenByALaterFlush(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		viewer, video := uuid.NewV7(), uuid.NewV7()
		s := f.open(t, NewSession{VideoID: video, ViewerID: &viewer})
		f.play(t, s.ID, 0, 1)

		// The end succeeds although its write fails: the session is ended in
		// the live store, and the write is owed to the next flush.
		f.store.writeErr = errors.New("database down")
		require.NoError(t, f.rec.End(ctx, s.ID))
		assert.ErrorIs(t, f.rec.End(ctx, s.ID), models.ErrEnded, "a repeated end finds it ended")
		f.store.writeErr = nil
		require.NoError(t, f.rec.Flush(ctx))

		stored, err := f.store.Session(ctx, s.ID)
		require.NoError(t, err)
		assert.NotNil(t, stored.EndedAt)
		p, err := f.store.Position(ctx, viewer, video)
		require.NoError(t, err)
		assert.InDelta(t, 10, p.Position, 0)
	})
}

func TestAReplicaWithoutTheSessionSeedsItFromTheDatabase(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		s := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c", Duration: 600})
		f.play(t, s.ID, 0, 1)
		require.NoError(t, f.rec.Flush(ctx))

		// A live store that lost the session, as after a Valkey restart.
		other := NewRecorder(testConfig(), f.store, newLive(t), NewMetrics(), nil, f.clock.now)
		f.clock.advance(10 * time.Second)
		require.NoError(t, other.Heartbeat(ctx, s.ID, Sample{Position: 20}))
		f.clock.advance(10 * time.Second)
		require.NoError(t, other.Heartbeat(ctx, s.ID, Sample{Position: 30}))
		require.NoError(t, other.Flush(ctx))

		batch := f.store.all()
		last := batch.Sessions[len(batch.Sessions)-1]
		// 10 written before; the first beat after seeding credits nothing,
		// as the previous sample's playing state is unknown.
		assert.InDelta(t, 20, last.Watched, 1e-9)
		assert.InDelta(t, 30, last.Position, 0)

		require.NoError(t, other.End(ctx, s.ID))
		// Ended in the database: a fresh live store refuses it after one read.
		third := NewRecorder(testConfig(), f.store, newLive(t), NewMetrics(), nil, f.clock.now)
		require.ErrorIs(t, third.Heartbeat(ctx, s.ID, Sample{Position: 40}), models.ErrEnded)
		require.ErrorIs(t, third.Heartbeat(ctx, s.ID, Sample{Position: 40}), models.ErrEnded)
	})
}

func TestAReplicaSharingTheLiveStoreSeesTheSameSession(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		other := NewRecorder(testConfig(), f.store, f.live, NewMetrics(), nil, f.clock.now)
		s := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c", Duration: 600})

		for i, r := range []*Recorder{other, f.rec, other, f.rec} {
			f.clock.advance(10 * time.Second)
			require.NoError(t, r.Heartbeat(ctx, s.ID, Sample{Position: float64(10 * (i + 1))}))
		}
		require.NoError(t, other.Flush(ctx))
		require.NoError(t, f.rec.Flush(ctx))

		batch := f.store.all()
		require.Len(t, batch.Sessions, 1, "one flush claimed it")
		assert.InDelta(t, 40, batch.Sessions[0].Watched, 1e-9)
		assert.Len(t, batch.Views, 1)
		assert.Len(t, batch.Heartbeats, 4, "each replica publishes its own heartbeats")
		assert.Zero(t, f.store.sessionReads, "no database read on the hot path")
	})
}

func TestSweepClosesSilentSessions(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		viewer := uuid.NewV7()
		s := f.open(t, NewSession{VideoID: uuid.NewV7(), ViewerID: &viewer})
		f.clock.advance(time.Minute)
		live := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c"})
		f.clock.advance(2 * time.Minute)

		require.NoError(t, f.rec.Sweep(ctx))
		assert.Equal(t, 1, f.store.closed)
		stored, err := f.store.Session(ctx, s.ID)
		require.NoError(t, err)
		assert.NotNil(t, stored.EndedAt)
		assert.Len(t, f.store.all().Positions, 1, "the ended session's resume position")
		assert.ErrorIs(t, f.rec.Heartbeat(ctx, s.ID, Sample{Position: 1}), models.ErrEnded)
		require.NoError(
			t,
			f.rec.Heartbeat(ctx, live.ID, Sample{Position: 1}),
			"not silent long enough",
		)
	})
}

func TestSweepEndsEveryBatch(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		ids := make([]uuid.UUID, sweepBatch+2)
		for i := range ids {
			ids[i] = f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c"}).ID
		}
		f.clock.advance(time.Hour)

		require.NoError(t, f.rec.Sweep(ctx))
		for _, id := range []uuid.UUID{ids[0], ids[len(ids)-1]} {
			assert.ErrorIs(t, f.rec.Heartbeat(ctx, id, Sample{}), models.ErrEnded)
		}
	})
}

func TestEndVideoAndForget(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		ctx := context.Background()
		video := uuid.NewV7()
		viewer := uuid.NewV7()
		a := f.open(t, NewSession{VideoID: video, ClientID: "a", Duration: 10})
		b := f.open(t, NewSession{VideoID: uuid.NewV7(), ViewerID: &viewer, Duration: 10})
		c := f.open(t, NewSession{VideoID: video, ClientID: "c", Duration: 10})
		f.play(t, b.ID, 0, 1)

		require.NoError(t, f.rec.EndVideo(ctx, video))
		assert.ErrorIs(t, f.rec.Heartbeat(ctx, a.ID, Sample{Position: 1}), models.ErrEnded)
		assert.ErrorIs(t, f.rec.Heartbeat(ctx, c.ID, Sample{Position: 1}), models.ErrEnded)

		require.NoError(t, f.rec.ForgetViewer(ctx, viewer))
		assert.ErrorIs(t, f.rec.Heartbeat(ctx, b.ID, Sample{Position: 20}), models.ErrNotFound)
		assert.ErrorIs(t, f.rec.End(ctx, b.ID), models.ErrNotFound)
		require.NoError(t, f.rec.ForgetVideo(ctx, video))
		require.NoError(t, f.rec.Flush(ctx))
		for _, s := range f.store.all().Sessions {
			assert.NotEqual(t, b.ID, s.ID, "a forgotten session is never written back")
			assert.NotEqual(t, a.ID, s.ID, "nor one of a forgotten video")
		}
		assert.Empty(t, f.store.all().Views)
	})
}

func TestLiveStoreFailuresAreReturned(t *testing.T) {
	f := newRecorderFixture(t, liveStores[playback.StoreMemory])
	ctx := context.Background()
	broken := errors.New("valkey down")
	f.rec.live = failingLive{err: broken}

	_, err := f.rec.Open(ctx, NewSession{VideoID: uuid.NewV7(), ClientID: "c"})
	require.ErrorIs(t, err, broken)
	require.ErrorIs(t, f.rec.Heartbeat(ctx, uuid.NewV7(), Sample{}), broken)
	require.ErrorIs(t, f.rec.End(ctx, uuid.NewV7()), broken)
	require.ErrorIs(t, f.rec.Flush(ctx), broken)
	require.ErrorIs(t, f.rec.Sweep(ctx), broken)
	require.ErrorIs(t, f.rec.EndVideo(ctx, uuid.NewV7()), broken)
	require.ErrorIs(t, f.rec.ForgetVideo(ctx, uuid.NewV7()), broken)
	require.ErrorIs(t, f.rec.ForgetViewer(ctx, uuid.NewV7()), broken)

	// Not live, and the database fails too.
	f.rec.live = failingLive{err: models.ErrNotLive}
	f.store.sessionErr = errors.New("database down")
	require.ErrorIs(t, f.rec.Heartbeat(ctx, uuid.NewV7(), Sample{}), f.store.sessionErr)
	// Seeding fails.
	f.store.sessionErr = nil
	s := NewSession{VideoID: uuid.NewV7(), ClientID: "c"}
	f.rec.live = NewMemorySessions(LiveOptionsFor(testConfig()))
	rec := f.open(t, s)
	require.NoError(t, f.rec.Flush(ctx))
	f.rec.live = failingLive{err: models.ErrNotLive, seedErr: broken}
	require.ErrorIs(t, f.rec.Heartbeat(ctx, rec.ID, Sample{}), broken)
	// Seeded, yet gone again.
	f.rec.live = failingLive{err: models.ErrNotLive}
	require.ErrorIs(t, f.rec.Heartbeat(ctx, rec.ID, Sample{}), models.ErrNotFound)
}

func TestARestoreFailureIsReported(t *testing.T) {
	f := newRecorderFixture(t, liveStores[playback.StoreMemory])
	ctx := context.Background()
	f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c"})
	f.rec.live = restoreFails{LiveSessions: f.live}
	f.store.writeErr = errors.New("database down")

	err := f.rec.Flush(ctx)
	require.ErrorIs(t, err, f.store.writeErr)
	require.ErrorContains(t, err, "restore failed")
}

func TestRunFlushesOnShutdown(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		f := newRecorderFixture(t, newLive)
		s := f.open(t, NewSession{VideoID: uuid.NewV7(), ClientID: "c"})
		f.play(t, s.ID, 0, 1)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- f.rec.Run(ctx) }()
		cancel()
		require.NoError(t, <-done)
		assert.Len(t, f.store.all().Heartbeats, 1)
	})
}

func TestDevices(t *testing.T) {
	for _, name := range []string{"web", "mobile", "tablet", "tv", "other"} {
		assert.Equal(t, name, DeviceName(ParseDevice(name)))
	}
	assert.Equal(t, contract.Device_DEVICE_UNSPECIFIED, ParseDevice("toaster"))
}
