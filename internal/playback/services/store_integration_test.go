package services

import (
	"context"
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	playbackmigrations "github.com/franco-grobler/streamy-backend/migrations/playback"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

func newStore(t *testing.T) (*Store, *pgtest.DB) {
	t.Helper()
	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB,
		migrate.Module{Schema: "playback", FS: playbackmigrations.FS()})
	require.NoError(t, err)
	ob, err := outbox.New("playback")
	require.NoError(t, err)

	return NewStore(db.DB, ob), db
}

func outboxCount(t *testing.T, db *pgtest.DB, subject string) int {
	t.Helper()
	var n int
	require.NoError(
		t,
		db.QueryRow(`select count(*) from playback.outbox where subject = $1`, subject).Scan(&n),
	)

	return n
}

func TestWriteBatchesHeartbeatsIntoMessages(t *testing.T) {
	store, db := newStore(t)
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Microsecond)
	viewer := uuid.NewV7()
	rec := models.SessionRecord{
		ID:              uuid.NewV7(),
		VideoID:         uuid.NewV7(),
		ViewerID:        &viewer,
		Device:          "web",
		StartedAt:       now,
		LastHeartbeatAt: &now,
		Position:        42,
		Watched:         31,
		Threshold:       30,
		ViewRecorded:    true,
	}

	hbs := make([]*contract.Heartbeat, 7)
	for i := range hbs {
		hbs[i] = &contract.Heartbeat{SessionId: rec.ID.String(), PositionSeconds: float64(i)}
	}
	sizes, err := store.Write(ctx, models.Batch{
		Sessions: []models.SessionRecord{rec},
		Positions: []models.ResumePosition{
			{ViewerID: viewer, VideoID: rec.VideoID, Position: 42, UpdatedAt: now},
		},
		Started:    []*contract.PlaybackSessionStarted{{SessionId: rec.ID.String()}},
		Heartbeats: hbs,
		Views:      []models.View{{Session: rec, At: now}},
	}, 3, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, []int{3, 3, 1}, sizes)
	assert.Equal(t, 3, outboxCount(t, db, contract.SubjectHeartbeatRecorded))
	assert.Equal(t, 1, outboxCount(t, db, contract.SubjectSessionStarted))
	assert.Equal(t, 1, outboxCount(t, db, contract.SubjectViewRecorded))

	var payload []byte
	require.NoError(t, db.QueryRow(`select payload from playback.outbox where subject = $1 limit 1`,
		contract.SubjectViewRecorded).Scan(&payload))
	var view contract.PlaybackViewRecorded
	require.NoError(t, proto.Unmarshal(payload, &view))
	assert.Equal(t, viewer.String(), view.GetViewerId())
	assert.Empty(t, view.GetClientId())

	stored, err := store.Session(ctx, rec.ID)
	require.NoError(t, err)
	assert.InDelta(t, 42, stored.Position, 0)
	assert.True(t, stored.ViewRecorded)
	assert.Nil(t, stored.EndedAt)

	// A second view within the window collapses into the first, even from a
	// new session.
	again := rec
	again.ID = uuid.NewV7()
	_, err = store.Write(
		ctx,
		models.Batch{Views: []models.View{{Session: again, At: now.Add(time.Minute)}}},
		3,
		time.Hour,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, outboxCount(t, db, contract.SubjectViewRecorded))

	// Outside the window it counts.
	_, err = store.Write(
		ctx,
		models.Batch{Views: []models.View{{Session: again, At: now.Add(2 * time.Hour)}}},
		3,
		time.Hour,
	)
	require.NoError(t, err)
	assert.Equal(t, 2, outboxCount(t, db, contract.SubjectViewRecorded))

	// An anonymous view counts per client.
	anon := models.SessionRecord{
		ID:        uuid.NewV7(),
		VideoID:   rec.VideoID,
		ClientID:  "c1",
		StartedAt: now,
	}
	ch := uuid.NewV7()
	anon.ChannelID = &ch
	_, err = store.Write(
		ctx,
		models.Batch{Views: []models.View{{Session: anon, At: now}}},
		3,
		time.Hour,
	)
	require.NoError(t, err)
	assert.Equal(t, 3, outboxCount(t, db, contract.SubjectViewRecorded))
}

func TestResumePositionsNeverGoBackInTime(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()
	viewer, video := uuid.NewV7(), uuid.NewV7()
	now := time.Now().UTC().Truncate(time.Microsecond)

	_, err := store.Position(ctx, viewer, video)
	require.ErrorIs(t, err, models.ErrNotFound)

	p, err := store.SetPosition(
		ctx,
		models.ResumePosition{ViewerID: viewer, VideoID: video, Position: 100, UpdatedAt: now},
	)
	require.NoError(t, err)
	assert.InDelta(t, 100, p.Position, 0)

	// An older sample, e.g. a session flush that lost the race with a PUT.
	p, err = store.SetPosition(ctx, models.ResumePosition{
		ViewerID: viewer, VideoID: video, Position: 10, UpdatedAt: now.Add(-time.Second),
	})
	require.NoError(t, err)
	assert.InDelta(t, 100, p.Position, 0)
}

func TestCloseSilentAndDeletions(t *testing.T) {
	store, db := newStore(t)
	ctx := context.Background()
	old := time.Now().Add(-time.Hour)
	viewer := uuid.NewV7()
	video := uuid.NewV7()
	rec := models.SessionRecord{
		ID:        uuid.NewV7(),
		VideoID:   video,
		ViewerID:  &viewer,
		StartedAt: old,
		Device:    "tv",
	}
	_, err := store.Write(ctx, models.Batch{
		Sessions: []models.SessionRecord{rec},
		Positions: []models.ResumePosition{
			{ViewerID: viewer, VideoID: video, Position: 1, UpdatedAt: old},
		},
		Views: []models.View{{Session: rec, At: old}},
	}, 10, time.Hour)
	require.NoError(t, err)

	n, err := store.CloseSilent(ctx, time.Now().Add(-time.Minute))
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	got, err := store.Session(ctx, rec.ID)
	require.NoError(t, err)
	assert.NotNil(t, got.EndedAt)

	inTx := func(fn func(tx *sql.Tx) error) {
		t.Helper()
		require.NoError(t, pg.InTx(ctx, db.DB, fn))
	}

	// Visibility changes apply newest-first.
	at := time.Now().UTC()
	inTx(func(tx *sql.Tx) error {
		applied, err := store.ApplyVisibility(ctx, tx, video, at)
		assert.True(t, applied)
		return err
	})
	inTx(func(tx *sql.Tx) error {
		applied, err := store.ApplyVisibility(ctx, tx, video, at.Add(-time.Second))
		assert.False(t, applied, "an older change is ignored")
		return err
	})
	inTx(func(tx *sql.Tx) error { return store.EndVideoSessions(ctx, tx, video) })

	inTx(func(tx *sql.Tx) error { return store.DeleteViewer(ctx, tx, viewer) })
	_, err = store.Session(ctx, rec.ID)
	require.ErrorIs(t, err, models.ErrNotFound)
	_, err = store.Position(ctx, viewer, video)
	require.ErrorIs(t, err, models.ErrNotFound)
	var views int
	require.NoError(t, db.QueryRow(`select count(*) from playback.recent_views`).Scan(&views))
	assert.Zero(t, views)

	inTx(func(tx *sql.Tx) error { return store.DeleteVideo(ctx, tx, video) })
	var vis int
	require.NoError(t, db.QueryRow(`select count(*) from playback.video_visibility`).Scan(&vis))
	assert.Zero(t, vis)
}

func TestAnOlderSessionStateNeverOverwritesANewerOne(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Microsecond)
	older, newer, ended := start.Add(
		10*time.Second,
	), start.Add(
		20*time.Second,
	), start.Add(
		25*time.Second,
	)
	base := models.SessionRecord{
		ID: uuid.NewV7(), VideoID: uuid.NewV7(), ClientID: "c", Device: "web", StartedAt: start,
		Threshold: 30,
	}

	fresh := base
	fresh.LastHeartbeatAt, fresh.EndedAt, fresh.Position, fresh.Watched = &newer, &ended, 20, 20
	fresh.ViewRecorded = true
	stale := base
	stale.LastHeartbeatAt, stale.Position, stale.Watched, stale.Buffering = &older, 10, 10, 3
	unplayed := base
	unplayed.Position = 99

	// Flushes on two replicas commit in the opposite order to their claims.
	for _, rec := range []models.SessionRecord{fresh, stale, unplayed} {
		_, err := store.Write(
			ctx,
			models.Batch{Sessions: []models.SessionRecord{rec}},
			10,
			time.Hour,
		)
		require.NoError(t, err)
	}

	got, err := store.Session(ctx, base.ID)
	require.NoError(t, err)
	assert.Equal(t, newer, *got.LastHeartbeatAt)
	assert.Equal(t, ended, *got.EndedAt)
	assert.InDelta(t, 20, got.Position, 0)
	assert.InDelta(t, 20, got.Watched, 0)
	assert.InDelta(t, 3, got.Buffering, 0)
	assert.True(t, got.ViewRecorded)
}
