package services

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	"github.com/franco-grobler/streamy-backend/pkg/cache/valkeytest"
)

var t0 = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)

// liveSession is an open session as Recorder.Open builds it.
func liveSession(viewer *uuid.UUID, video uuid.UUID, at time.Time) models.LiveSession {
	return models.LiveSession{
		Record: models.SessionRecord{
			ID: uuid.NewV7(), VideoID: video, ViewerID: viewer, ClientID: "c", Device: "web",
			StartedAt: at, Threshold: 30,
		},
		Playing: true, Last: at, ResumeAt: at, Dirty: true,
	}
}

func beat(at time.Time, pos float64) models.Beat {
	return models.Beat{Now: at, Position: pos, Rate: 1, Quality: "720p"}
}

func TestLiveContractOpenSeedAndRefusals(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		live := newLive(t)
		ctx := context.Background()
		viewer := uuid.NewV7()
		s := liveSession(&viewer, uuid.NewV7(), t0)

		require.NoError(t, live.Open(ctx, s))
		require.Error(t, live.Open(ctx, s), "an id is opened once")

		other := s
		other.Record.Watched = 999
		seeded, err := live.Seed(ctx, other)
		require.NoError(t, err)
		assert.False(t, seeded, "a held session is not seeded over")

		_, err = live.Heartbeat(ctx, uuid.NewV7(), beat(t0, 1))
		require.ErrorIs(t, err, models.ErrNotLive)
		_, err = live.End(ctx, uuid.NewV7(), t0)
		require.ErrorIs(t, err, models.ErrNotLive)

		res, err := live.Heartbeat(ctx, s.Record.ID, beat(t0.Add(10*time.Second), 10))
		require.NoError(t, err)
		assert.Equal(t, s.Record.VideoID, res.VideoID)
		assert.Equal(t, &viewer, res.ViewerID)
		assert.False(t, res.Switched, "the first quality is not a switch")
		res, err = live.Heartbeat(
			ctx,
			s.Record.ID,
			models.Beat{Now: t0.Add(20 * time.Second), Position: 20, Quality: "1080p"},
		)
		require.NoError(t, err)
		assert.True(t, res.Switched)

		c, err := live.End(ctx, s.Record.ID, t0.Add(30*time.Second))
		require.NoError(t, err)
		assert.True(t, c.Session)
		assert.True(t, c.Resume, "an ended viewer's position is always due")
		assert.False(t, c.View)
		assert.InDelta(t, 20, c.State.Record.Watched, 1e-9, "the seed did not replace it")
		assert.Equal(t, t0.Add(30*time.Second), *c.State.Record.EndedAt)
		assert.Equal(t, t0.Add(20*time.Second), c.State.PositionTime)

		_, err = live.Heartbeat(ctx, s.Record.ID, beat(t0.Add(time.Minute), 30))
		require.ErrorIs(t, err, models.ErrEnded)
		_, err = live.End(ctx, s.Record.ID, t0.Add(time.Minute))
		require.ErrorIs(t, err, models.ErrEnded)
		claims, err := live.Claim(ctx, t0.Add(time.Hour), 10)
		require.NoError(t, err)
		assert.Empty(t, claims, "End claimed everything owed")
	})
}

func TestLiveContractSeedingAnEndedSessionRefusesIt(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		live := newLive(t)
		ctx := context.Background()
		s := liveSession(nil, uuid.NewV7(), t0)
		ended := t0.Add(time.Minute)
		s.Record.EndedAt, s.Dirty = &ended, false

		seeded, err := live.Seed(ctx, s)
		require.NoError(t, err)
		assert.True(t, seeded)
		_, err = live.Heartbeat(ctx, s.Record.ID, beat(t0.Add(2*time.Minute), 1))
		require.ErrorIs(t, err, models.ErrEnded)
		swept, err := live.Sweep(ctx, t0.Add(time.Hour), t0.Add(50*time.Minute), 10)
		require.NoError(t, err)
		assert.Empty(t, swept)
	})
}

func TestLiveContractClaimRestoreAndResumeRequeue(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		live := newLive(t)
		ctx := context.Background()
		viewer := uuid.NewV7()
		s := liveSession(&viewer, uuid.NewV7(), t0)
		s.Record.Threshold = 10
		require.NoError(t, live.Open(ctx, s))
		_, err := live.Heartbeat(ctx, s.Record.ID, beat(t0.Add(10*time.Second), 10))
		require.NoError(t, err)

		claims, err := live.Claim(ctx, t0.Add(10*time.Second), 10)
		require.NoError(t, err)
		require.Len(t, claims, 1)
		c := claims[0]
		assert.True(t, c.Session)
		assert.True(t, c.View)
		assert.False(t, c.Resume, "the resume interval has not passed")
		assert.Equal(t, t0.Add(10*time.Second), c.State.ViewAt)

		claims, err = live.Claim(ctx, t0.Add(10*time.Second), 10)
		require.NoError(t, err)
		assert.Empty(t, claims, "a claim is exclusive")

		// The write failed: everything comes back, the position due at once.
		c.Resume = true
		require.NoError(t, live.Restore(ctx, []models.Claim{c}, t0.Add(11*time.Second)))
		require.NoError(t, live.Restore(ctx, nil, t0))
		claims, err = live.Claim(ctx, t0.Add(11*time.Second), 10)
		require.NoError(t, err)
		require.Len(t, claims, 1)
		assert.True(t, claims[0].Session)
		assert.True(t, claims[0].View)
		assert.True(t, claims[0].Resume)

		// A restored claim of a forgotten session is dropped.
		n, err := live.ForgetViewer(ctx, viewer)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		require.NoError(t, live.Restore(ctx, claims, t0.Add(12*time.Second)))
		claims, err = live.Claim(ctx, t0.Add(time.Hour), 10)
		require.NoError(t, err)
		assert.Empty(t, claims)
	})
}

func TestLiveContractResumeIsRequeuedUntilDue(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		live := newLive(t)
		ctx := context.Background()
		viewer := uuid.NewV7()
		s := liveSession(&viewer, uuid.NewV7(), t0)
		require.NoError(t, live.Open(ctx, s))
		_, err := live.Heartbeat(ctx, s.Record.ID, beat(t0.Add(10*time.Second), 10))
		require.NoError(t, err)

		claims, err := live.Claim(ctx, t0.Add(10*time.Second), 10)
		require.NoError(t, err)
		require.Len(t, claims, 1)
		assert.False(t, claims[0].Resume)

		due := t0.Add(time.Hour) // testConfig's resume interval, from ResumeAt.
		claims, err = live.Claim(ctx, due.Add(-time.Microsecond), 10)
		require.NoError(t, err)
		assert.Empty(t, claims, "not due yet")
		claims, err = live.Claim(ctx, due, 10)
		require.NoError(t, err)
		require.Len(t, claims, 1)
		assert.True(t, claims[0].Resume)
		assert.False(t, claims[0].Session)
	})
}

func TestLiveContractSweepEndVideoAndForget(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		live := newLive(t)
		ctx := context.Background()
		video, viewer := uuid.NewV7(), uuid.NewV7()
		a := liveSession(&viewer, video, t0)
		b := liveSession(nil, video, t0.Add(time.Minute))
		other := liveSession(nil, uuid.NewV7(), t0)
		for _, s := range []models.LiveSession{a, b, other} {
			require.NoError(t, live.Open(ctx, s))
		}

		swept, err := live.Sweep(ctx, t0.Add(2*time.Minute), t0.Add(30*time.Second), 1)
		require.NoError(t, err)
		require.Len(t, swept, 1, "limited to one")
		swept2, err := live.Sweep(ctx, t0.Add(2*time.Minute), t0.Add(30*time.Second), 10)
		require.NoError(t, err)
		require.Len(t, swept2, 1)
		assert.ElementsMatch(t, []uuid.UUID{a.Record.ID, other.Record.ID},
			[]uuid.UUID{swept[0].ID, swept2[0].ID})
		assert.Equal(t, t0.Add(2*time.Minute), *swept[0].EndedAt)

		ended, err := live.EndVideo(ctx, video, t0.Add(3*time.Minute))
		require.NoError(t, err)
		require.Len(t, ended, 1, "a was already ended")
		assert.Equal(t, b.Record.ID, ended[0].ID)
		ended, err = live.EndVideo(ctx, video, t0.Add(3*time.Minute))
		require.NoError(t, err)
		assert.Empty(t, ended)

		n, err := live.ForgetVideo(ctx, video)
		require.NoError(t, err)
		assert.Zero(t, n, "both were ended")
		n, err = live.ForgetVideo(ctx, video)
		require.NoError(t, err)
		assert.Zero(t, n)
		_, err = live.Heartbeat(ctx, a.Record.ID, beat(t0.Add(4*time.Minute), 1))
		require.ErrorIs(t, err, models.ErrNotFound, "forgotten")
		seeded, err := live.Seed(ctx, a)
		require.NoError(t, err)
		assert.False(t, seeded, "a tombstone is not seeded over")

		claims, err := live.Claim(ctx, t0.Add(time.Hour), 10)
		require.NoError(t, err)
		require.Len(t, claims, 1, "only the other video's session is written")
		assert.Equal(t, other.Record.ID, claims[0].State.Record.ID)
	})
}

func TestLiveContractConcurrentClaimsAreExclusive(t *testing.T) {
	eachLive(t, func(t *testing.T, newLive liveStore) {
		live := newLive(t)
		ctx := context.Background()
		const sessions = 60
		for range sessions {
			require.NoError(t, live.Open(ctx, liveSession(nil, uuid.NewV7(), t0)))
		}

		var (
			mu   sync.Mutex
			seen = map[uuid.UUID]int{}
			wg   sync.WaitGroup
		)
		for range 6 {
			wg.Go(func() {
				for {
					claims, err := live.Claim(ctx, t0, 4)
					assert.NoError(t, err)
					if len(claims) == 0 {
						return
					}
					mu.Lock()
					for _, c := range claims {
						seen[c.State.Record.ID]++
					}
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		assert.Len(t, seen, sessions)
		for id, n := range seen {
			assert.Equal(t, 1, n, "session %s claimed once", id)
		}
	})
}

// TestValkeyCreditsExactlyAsMemory drives both stores with the same random
// heartbeats and requires identical state: the Lua script is the Go rule.
func TestValkeyCreditsExactlyAsMemory(t *testing.T) {
	valkeyLive := liveStores[playback.StoreValkey](t)
	memoryLive := liveStores[playback.StoreMemory](t)
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(1, 2))

	for range 20 {
		viewer := uuid.NewV7()
		s := liveSession(&viewer, uuid.NewV7(), t0)
		s.Record.Threshold = 15 + rng.Float64()*60
		require.NoError(t, valkeyLive.Open(ctx, s))
		require.NoError(t, memoryLive.Open(ctx, s))

		now, pos := t0, 0.0
		for range 40 {
			now = now.Add(time.Duration(rng.Int64N(int64(25*time.Second))) - 3*time.Second)
			pos += rng.Float64()*14 - 2
			b := models.Beat{
				Now: now, Position: pos, Rate: []float64{1, 1, 1.5, 0.75, 2}[rng.IntN(5)],
				Quality:   []string{"", "720p", "1080p"}[rng.IntN(3)],
				Buffering: rng.IntN(6) == 0, Paused: rng.IntN(8) == 0,
			}
			fromValkey, err := valkeyLive.Heartbeat(ctx, s.Record.ID, b)
			require.NoError(t, err)
			fromMemory, err := memoryLive.Heartbeat(ctx, s.Record.ID, b)
			require.NoError(t, err)
			require.Equal(t, fromMemory, fromValkey)
		}

		end := now.Add(time.Second)
		fromValkey, err := valkeyLive.End(ctx, s.Record.ID, end)
		require.NoError(t, err)
		fromMemory, err := memoryLive.End(ctx, s.Record.ID, end)
		require.NoError(t, err)
		require.Equal(t, fromMemory, fromValkey)
	}
}

func newValkeyLive(t *testing.T) (*ValkeySessions, valkey.Client) {
	t.Helper()
	client := valkeytest.New(t, 0)

	return NewValkeySessions(
		client,
		valkeytest.Prefix(t, client),
		LiveOptionsFor(testConfig()),
	), client
}

func TestValkeyKeysExpireAfterTheLiveTTL(t *testing.T) {
	live, client := newValkeyLive(t)
	ctx := context.Background()
	viewer := uuid.NewV7()
	s := liveSession(&viewer, uuid.NewV7(), t0)
	require.NoError(t, live.Open(ctx, s))

	want := testConfig().LiveTTL()
	assert.Equal(t, 3*time.Minute, want, "timeout 2m, sweep 30s, flush slack 30s")
	for _, key := range []string{
		live.key(s.Record.ID), live.videoIndex(s.Record.VideoID), live.viewerIndex(viewer),
	} {
		ttl, err := client.Do(ctx, client.B().Pttl().Key(key).Build()).AsInt64()
		require.NoError(t, err)
		assert.InDelta(t, want.Milliseconds(), ttl, 2000, key)
	}
}

func TestValkeyScriptsSurviveAScriptFlush(t *testing.T) {
	live, client := newValkeyLive(t)
	ctx := context.Background()
	s := liveSession(nil, uuid.NewV7(), t0)
	require.NoError(t, live.Open(ctx, s))
	require.NoError(t, client.Do(ctx, client.B().ScriptFlush().Build()).Error())

	_, err := live.Heartbeat(ctx, s.Record.ID, beat(t0.Add(time.Second), 1))
	require.NoError(t, err, "EVALSHA falls back to EVAL and caches the script again")
}

func TestValkeyFailuresAreErrors(t *testing.T) {
	live, client := newValkeyLive(t)
	ctx := context.Background()
	client.Close()
	id := uuid.NewV7()

	require.Error(t, live.Open(ctx, liveSession(nil, uuid.NewV7(), t0)))
	_, err := live.Seed(ctx, liveSession(nil, uuid.NewV7(), t0))
	require.Error(t, err)
	_, err = live.Heartbeat(ctx, id, beat(t0, 1))
	require.Error(t, err)
	_, err = live.End(ctx, id, t0)
	require.Error(t, err)
	_, err = live.Claim(ctx, t0, 1)
	require.Error(t, err)
	require.Error(t, live.Restore(ctx, []models.Claim{{State: liveSession(nil, id, t0)}}, t0))
	_, err = live.Sweep(ctx, t0, t0, 1)
	require.Error(t, err)
	_, err = live.EndVideo(ctx, id, t0)
	require.Error(t, err)
	_, err = live.ForgetVideo(ctx, id)
	require.Error(t, err)
	_, err = live.ForgetViewer(ctx, id)
	require.Error(t, err)
}

func TestValkeyRejectsCorruptState(t *testing.T) {
	live, client := newValkeyLive(t)
	ctx := context.Background()
	s := liveSession(nil, uuid.NewV7(), t0)
	require.NoError(t, live.Open(ctx, s))

	for field, value := range map[string]string{"w": "lots", "st": "noon", "ch": "not-a-uuid"} {
		require.NoError(t, client.Do(ctx, client.B().Hset().Key(live.key(s.Record.ID)).
			FieldValue().FieldValue(field, value).Build()).Error())
	}
	claims, err := live.Claim(ctx, t0, 10)
	require.ErrorContains(t, err, "decode live session")
	assert.Nil(t, claims)

	require.NoError(t, client.Do(ctx, client.B().Hset().Key(live.key(s.Record.ID)).
		FieldValue().FieldValue("vid", "not-a-uuid").Build()).Error())
	_, err = live.Heartbeat(ctx, s.Record.ID, beat(t0, 1))
	require.Error(t, err)
	_, err = live.End(ctx, s.Record.ID, t0)
	require.Error(t, err)
}

func TestValkeyDefaultsAndRefusals(t *testing.T) {
	assert.Equal(t, DefaultLivePrefix, NewValkeySessions(nil, "", LiveOptions{}).prefix)
	require.ErrorIs(t, refusal("missing"), models.ErrNotLive)
	require.ErrorIs(t, refusal("removed"), models.ErrNotFound)
	require.ErrorIs(t, refusal("ended"), models.ErrEnded)
	require.ErrorContains(t, refusal("odd"), "unexpected")

	_, err := decodeLive("not-a-uuid", nil)
	require.Error(t, err)
	assert.Equal(t, "ok", outcomeOf(nil))
	assert.Equal(t, "error", outcomeOf(assert.AnError))
}

func TestMemorySweepDropsExpiredTombstones(t *testing.T) {
	live := NewMemorySessions(LiveOptionsFor(testConfig()))
	ctx := context.Background()
	s := liveSession(nil, uuid.NewV7(), t0)
	require.NoError(t, live.Open(ctx, s))
	_, err := live.End(ctx, s.Record.ID, t0)
	require.NoError(t, err)

	_, err = live.Sweep(ctx, t0.Add(time.Minute), t0, 10)
	require.NoError(t, err)
	assert.Len(t, live.sessions, 1, "kept within the TTL")
	_, err = live.Sweep(ctx, t0.Add(time.Hour), t0, 10)
	require.NoError(t, err)
	assert.Empty(t, live.sessions, "dropped after it")
}
