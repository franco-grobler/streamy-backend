package services

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/protobuf/proto"

	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	"github.com/franco-grobler/streamy-backend/pkg/cache/valkeytest"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// cluster is two replicas sharing one Valkey and one Postgres, as two
// monolith pods behind one Service.
type cluster struct {
	db       *pgtest.DB
	store    *Store
	client   valkey.Client
	clock    *clock
	replicas [2]*Recorder
}

// newCluster builds the replicas on Valkey database valkeyDB.
func newCluster(t *testing.T, valkeyDB int) *cluster {
	t.Helper()
	client := valkeytest.New(t, valkeyDB)
	prefix := valkeytest.Prefix(t, client)
	store, db := newStore(t)
	c := &cluster{db: db, store: store, client: client, clock: newClock()}
	for i := range c.replicas {
		live := NewValkeySessions(client, prefix, LiveOptionsFor(testConfig()))
		c.replicas[i] = NewRecorder(testConfig(), store, live, NewMetrics(), nil, c.clock.now)
	}

	return c
}

// drain flushes until nothing is owed: a flush claims at most MaxBatch
// sessions, and the run loop would flush again at once.
func (c *cluster) drain(t *testing.T) {
	t.Helper()
	for range 20 {
		for _, r := range c.replicas {
			require.NoError(t, r.Flush(context.Background()))
		}
	}
}

func (c *cluster) stored(t *testing.T, id uuid.UUID) *models.SessionRecord {
	t.Helper()
	rec, err := c.store.Session(context.Background(), id)
	require.NoError(t, err)

	return rec
}

func (c *cluster) outbox(t *testing.T, subject string) int {
	t.Helper()

	return outboxCount(t, c.db, subject)
}

// heartbeatsPublished counts the heartbeats in heartbeat.recorded messages.
func (c *cluster) heartbeatsPublished(t *testing.T) int {
	t.Helper()
	var total int
	rows, err := c.db.Query(`select payload from playback.outbox where subject = $1`,
		contract.SubjectHeartbeatRecorded)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var payload []byte
		require.NoError(t, rows.Scan(&payload))
		var msg contract.PlaybackHeartbeatRecorded
		require.NoError(t, proto.Unmarshal(payload, &msg))
		total += len(msg.GetHeartbeats())
	}
	require.NoError(t, rows.Err())

	return total
}

// script is one beat of a session's playback: who receives it, and how far
// the clock and the position move.
type step struct {
	replica int
	advance time.Duration
	moved   float64
	paused  bool
}

// playback is a viewer watching 70 seconds, pausing, seeking, then 30 more.
var playbackSteps = func() []step {
	var steps []step
	for i := range 7 {
		steps = append(steps, step{replica: i % 2, advance: 10 * time.Second, moved: 10})
	}
	steps = append(steps,
		step{replica: 1, advance: 10 * time.Second, paused: true},
		step{replica: 0, advance: 10 * time.Second, paused: true},
		step{replica: 1, advance: 10 * time.Second, moved: 300}, // A seek.
	)
	for i := range 3 {
		steps = append(steps, step{replica: i % 2, advance: 10 * time.Second, moved: 10})
	}

	return steps
}()

// run plays steps on the given recorders and ends the session; with one
// recorder every step goes to it.
func runSteps(t *testing.T, recorders []*Recorder, clk *clock, steps []step) models.SessionRecord {
	t.Helper()
	ctx := context.Background()
	viewer := uuid.NewV7()
	s, err := recorders[0].Open(
		ctx,
		NewSession{VideoID: uuid.NewV7(), ViewerID: &viewer, Duration: 600},
	)
	require.NoError(t, err)

	pos := 0.0
	for i, st := range steps {
		r := recorders[st.replica%len(recorders)]
		clk.advance(st.advance)
		pos += st.moved
		require.NoError(
			t,
			r.Heartbeat(ctx, s.ID, Sample{Position: pos, Rate: 1, Paused: st.paused}),
		)
		if i%3 == 2 {
			// Each replica flushes on its own schedule.
			require.NoError(t, recorders[(i/3)%len(recorders)].Flush(ctx))
		}
	}
	require.NoError(t, recorders[len(recorders)-1].End(ctx, s.ID))
	for _, r := range recorders {
		require.NoError(t, r.Flush(ctx))
	}

	return s
}

func TestTwoReplicasCountASessionAsOneReplicaDoes(t *testing.T) {
	// The reference: one replica holding the session in memory.
	single, singleDB := newStore(t)
	singleClock := newClock()
	one := NewRecorder(testConfig(), single, nil, NewMetrics(), nil, singleClock.now)
	want := runSteps(t, []*Recorder{one}, singleClock, playbackSteps)
	wantRec, err := single.Session(context.Background(), want.ID)
	require.NoError(t, err)

	c := newCluster(t, 0)
	got := runSteps(t, c.replicas[:], c.clock, playbackSteps)
	gotRec := c.stored(t, got.ID)

	assert.InDelta(
		t,
		100,
		wantRec.Watched,
		1e-9,
		"70 + 30 played seconds; pauses and the seek credit nothing",
	)
	assert.InDelta(t, wantRec.Watched, gotRec.Watched, 1e-9)
	assert.InDelta(t, wantRec.Position, gotRec.Position, 0)
	assert.Equal(t, wantRec.LastHeartbeatAt, gotRec.LastHeartbeatAt)
	assert.NotNil(t, gotRec.EndedAt)
	assert.True(t, gotRec.ViewRecorded)
	assert.Equal(t, 1, outboxCount(t, singleDB, contract.SubjectViewRecorded))
	assert.Equal(
		t,
		1,
		c.outbox(t, contract.SubjectViewRecorded),
		"exactly one view across replicas",
	)
	assert.Equal(t, len(playbackSteps), c.heartbeatsPublished(t))
}

func TestConcurrentHeartbeatsOnBothReplicas(t *testing.T) {
	c := newCluster(t, 0)
	ctx := context.Background()
	const (
		sessions = 12
		beats    = 20
	)

	ids := make([]uuid.UUID, sessions)
	for i := range ids {
		s, err := c.replicas[i%2].Open(
			ctx,
			NewSession{VideoID: uuid.NewV7(), ClientID: "c", Duration: 600},
		)
		require.NoError(t, err)
		ids[i] = s.ID
	}

	// Both replicas flush continuously while the heartbeats arrive.
	stop := make(chan struct{})
	var flushers sync.WaitGroup
	for _, r := range c.replicas {
		flushers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					assert.NoError(t, r.Flush(ctx))
				}
			}
		})
	}

	// Two goroutines per session, one on each replica, each reporting the
	// session's progress as the clock advances. Their beats interleave in
	// any order.
	var (
		sent atomic.Int64
		wg   sync.WaitGroup
	)
	for _, id := range ids {
		for replica := range c.replicas {
			wg.Go(func() {
				for range beats {
					c.clock.advance(time.Second)
					elapsed := c.clock.now().Sub(newClock().t).Seconds()
					assert.NoError(
						t,
						c.replicas[replica].Heartbeat(ctx, id, Sample{Position: elapsed, Rate: 1}),
					)
					sent.Add(1)
				}
			})
		}
	}
	wg.Wait()
	close(stop)
	flushers.Wait()
	c.drain(t)

	total := c.clock.now().Sub(newClock().t).Seconds()
	views := 0
	for _, id := range ids {
		rec := c.stored(t, id)
		assert.LessOrEqual(t, rec.Watched, total+1e-9, "never more than the wall clock")
		assert.Positive(t, rec.Watched)
		if rec.ViewRecorded {
			views++
		}
	}
	assert.Equal(
		t,
		views,
		c.outbox(t, contract.SubjectViewRecorded),
		"one view per session that crossed",
	)
	assert.Positive(t, views)
	assert.Equal(t, int(sent.Load()), c.heartbeatsPublished(t), "no heartbeat is lost or doubled")
}

func TestASessionIsSeededAfterValkeyLosesIt(t *testing.T) {
	// A database of its own, so flushing it touches no other test.
	c := newCluster(t, 7)
	ctx := context.Background()
	viewer := uuid.NewV7()
	s, err := c.replicas[0].Open(
		ctx,
		NewSession{VideoID: uuid.NewV7(), ViewerID: &viewer, Duration: 600},
	)
	require.NoError(t, err)
	for i := range 4 {
		c.clock.advance(10 * time.Second)
		require.NoError(
			t,
			c.replicas[i%2].Heartbeat(ctx, s.ID, Sample{Position: float64(10 * (i + 1))}),
		)
	}
	require.NoError(t, c.replicas[0].Flush(ctx))
	require.Equal(t, 1, c.outbox(t, contract.SubjectViewRecorded))

	require.NoError(t, c.client.Do(ctx, c.client.B().Flushdb().Build()).Error())

	// Both replicas get a heartbeat at once: one seeds, the other finds it
	// seeded.
	var wg sync.WaitGroup
	c.clock.advance(10 * time.Second)
	for _, r := range c.replicas {
		wg.Go(func() { assert.NoError(t, r.Heartbeat(ctx, s.ID, Sample{Position: 50})) })
	}
	wg.Wait()
	for i := range 3 {
		c.clock.advance(10 * time.Second)
		require.NoError(
			t,
			c.replicas[i%2].Heartbeat(ctx, s.ID, Sample{Position: float64(60 + 10*i)}),
		)
	}
	require.NoError(t, c.replicas[1].End(ctx, s.ID))

	rec := c.stored(t, s.ID)
	// 40 before; the first beats after seeding credit nothing; then 30.
	assert.InDelta(t, 70, rec.Watched, 1e-9)
	assert.InDelta(t, 80, rec.Position, 0)
	assert.NotNil(t, rec.EndedAt)
	assert.Equal(t, 1, c.outbox(t, contract.SubjectViewRecorded), "the view is not counted again")
	p, err := c.store.Position(ctx, viewer, s.VideoID)
	require.NoError(t, err)
	assert.InDelta(t, 80, p.Position, 0)
}

func TestEndRacingAFlushKeepsTheFinalState(t *testing.T) {
	c := newCluster(t, 0)
	ctx := context.Background()
	const sessions = 20

	type opened struct {
		rec    models.SessionRecord
		viewer uuid.UUID
	}
	all := make([]opened, sessions)
	for i := range all {
		viewer := uuid.NewV7()
		s, err := c.replicas[0].Open(
			ctx,
			NewSession{VideoID: uuid.NewV7(), ViewerID: &viewer, Duration: 600},
		)
		require.NoError(t, err)
		all[i] = opened{s, viewer}
	}
	for beat := range 5 {
		c.clock.advance(10 * time.Second)
		for i, o := range all {
			require.NoError(t, c.replicas[(i+beat)%2].Heartbeat(ctx, o.rec.ID,
				Sample{Position: float64(10 * (beat + 1))}))
		}
	}

	// Replica 1 flushes in a loop while replica 0 ends every session.
	stop := make(chan struct{})
	var flusher sync.WaitGroup
	flusher.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				assert.NoError(t, c.replicas[1].Flush(ctx))
			}
		}
	})
	var enders sync.WaitGroup
	for _, o := range all {
		enders.Go(func() { assert.NoError(t, c.replicas[0].End(ctx, o.rec.ID)) })
	}
	enders.Wait()
	close(stop)
	flusher.Wait()

	for _, o := range all {
		rec := c.stored(t, o.rec.ID)
		assert.NotNil(t, rec.EndedAt, "ended")
		assert.InDelta(t, 50, rec.Watched, 1e-9)
		assert.InDelta(t, 50, rec.Position, 0)
		p, err := c.store.Position(ctx, o.viewer, o.rec.VideoID)
		require.NoError(t, err)
		assert.InDelta(t, 50, p.Position, 0, "the final resume position")
	}
	assert.Equal(t, sessions, c.outbox(t, contract.SubjectViewRecorded))
}
