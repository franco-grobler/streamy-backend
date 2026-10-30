package services_test

import (
	"context"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/internal/search/searchtest"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

func job(t *testing.T, e *searchtest.Env, id uuid.UUID) (string, int64, string) {
	t.Helper()

	var (
		state, reason string
		n             int64
	)
	require.NoError(t, e.DB.QueryRow(`select state, documents_indexed, coalesce(failure_reason, '')
		from search.reindex_jobs where id = $1`, id.String()).Scan(&state, &n, &reason))

	return state, n, reason
}

func indexNames(t *testing.T, e *searchtest.Env) []string {
	t.Helper()

	rows, err := e.DB.Query(`select indexname from pg_indexes
		where schemaname = 'search' and tablename = 'documents' order by indexname`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var n string
		require.NoError(t, rows.Scan(&n))
		names = append(names, n)
	}

	return names
}

// A rebuild re-reads every entity the index has heard of from its owner: what
// changed without an event is corrected, and the table is swapped in with
// the live table's indexes and constraints under their own names.
func TestReindexRebuildsFromThePorts(t *testing.T) {
	e := searchtest.New(t)
	owner := uuid.NewV7()
	channel := e.CreateChannel(t, owner, "@owls", "Owls at night")
	renamed := e.PublishVideo(t, channel, "Barn owl", "")
	hidden := e.PublishVideo(t, channel, "Snowy owl", "")
	unchanged := e.PublishVideo(t, channel, "Tawny owl", "")
	playlist := e.CreatePlaylist(t, owner, channel, "Owl playlist")
	e.Engagement.Set(unchanged.String(), 500, 50)
	before := indexNames(t, e)

	// Changes whose events were lost.
	v := e.Video.Get(renamed.String())
	v.Title = "Great horned owl"
	e.Video.Put(v)
	v = e.Video.Get(hidden.String())
	v.Visibility = videocontract.Visibility_VISIBILITY_PRIVATE
	e.Video.Put(v)

	queued, err := e.Service.Reindex(t.Context(), nil, nil)
	require.NoError(t, err)
	assert.Equal(t, models.JobQueued, queued.State)

	_, err = e.Service.Reindex(t.Context(), nil, nil)
	assert.ErrorIs(t, err, models.ErrReindexRunning, "one rebuild at a time")

	e.Clock.Advance(time.Minute) // events above were applied before the rebuild began
	ran, err := e.Service.ReindexOnce(t.Context())
	require.NoError(t, err)
	assert.True(t, ran)

	state, n, reason := job(t, e, queued.ID)
	assert.Equal(t, "completed", state, reason)
	assert.Equal(t, int64(4), n, "the channel, two videos and the playlist")

	assert.Equal(t, []uuid.UUID{renamed}, find(t, e, "horned"))
	assert.Empty(t, find(t, e, "barn"))
	assert.False(t, e.Indexed(t, hidden))
	assert.True(t, e.Indexed(t, channel))
	assert.True(t, e.Indexed(t, playlist))
	d, err := e.Service.GetDocument(t.Context(), unchanged)
	require.NoError(t, err)
	assert.Equal(t, int64(500), d.Views, "counters are re-read too")

	assert.Equal(t, before, indexNames(t, e), "indexes keep their names")
	assert.Equal(t, 1, e.Count(t, `select count(*) from pg_constraint
		where conname = 'documents_pkey' and connamespace = 'search'::regnamespace`))
	assert.Zero(t, e.Count(t, `select count(*) from pg_tables
		where schemaname = 'search' and tablename = 'documents_rebuild'`))

	ran, err = e.Service.ReindexOnce(t.Context())
	require.NoError(t, err)
	assert.False(t, ran, "nothing queued")

	_, err = e.Service.Reindex(t.Context(), nil, nil)
	assert.NoError(t, err, "a finished rebuild does not block the next")
}

// Restricted to one type, a rebuild carries the others over untouched.
func TestReindexOneType(t *testing.T) {
	e := searchtest.New(t)
	owner := uuid.NewV7()
	channel := e.CreateChannel(t, owner, "@herons", "Herons")
	video := e.PublishVideo(t, channel, "Grey heron", "")

	e.Users.Remove(channel.String()) // would be dropped by a channel rebuild
	v := e.Video.Get(video.String())
	v.Title = "Purple heron"
	e.Video.Put(v)

	typ := models.TypeVideo
	queued, err := e.Service.Reindex(t.Context(), &typ, nil)
	require.NoError(t, err)
	e.Clock.Advance(time.Minute)
	_, err = e.Service.ReindexOnce(t.Context())
	require.NoError(t, err)

	state, _, _ := job(t, e, queued.ID)
	assert.Equal(t, "completed", state)
	assert.True(t, e.Indexed(t, channel), "channels were not rebuilt")
	assert.Equal(t, []uuid.UUID{video}, ids(t, e, models.Query{
		Text: "purple", Types: []models.EntityType{models.TypeVideo},
	}))
}

// With since, only documents whose source changed after it are rebuilt; the
// rest are carried over as they are.
func TestReindexSince(t *testing.T) {
	e := searchtest.New(t)
	channel := uuid.NewV7()
	old := e.PublishVideo(t, channel, "Old swan", "")
	fresh := e.PublishVideo(t, channel, "Fresh swan", "")
	notIndexed := e.PublishVideo(t, channel, "Lost swan", "")
	_, err := e.DB.Exec(`delete from search.documents where entity_id = $1`, notIndexed.String())
	require.NoError(t, err)

	since := e.Clock.Now().Add(time.Hour)
	for _, id := range []uuid.UUID{old, notIndexed} {
		v := e.Video.Get(id.String())
		v.Title += " renamed"
		e.Video.Put(v)
	}
	v := e.Video.Get(fresh.String())
	v.Title = "Fresh goose"
	v.UpdatedAt = timestamppb.New(since.Add(time.Minute))
	e.Video.Put(v)

	_, err = e.Service.Reindex(t.Context(), nil, &since)
	require.NoError(t, err)
	e.Clock.Advance(time.Minute)
	_, err = e.Service.ReindexOnce(t.Context())
	require.NoError(t, err)

	assert.Equal(t, []uuid.UUID{old}, find(t, e, "old"), "unchanged since, kept as it was")
	assert.Empty(t, find(t, e, "renamed old"))
	assert.Equal(t, []uuid.UUID{fresh}, find(t, e, "goose"))
	assert.Equal(t, []uuid.UUID{notIndexed}, find(t, e, "lost"),
		"an unchanged entity missing from the index is indexed fresh")
}

// An event applied while a rebuild runs wins over what the rebuild read: a
// video hidden mid-rebuild stays hidden after the swap.
func TestReindexKeepsEventsAppliedMeanwhile(t *testing.T) {
	e := searchtest.New(t)
	channel := uuid.NewV7()
	first := e.PublishVideo(t, channel, "Kestrel", "")
	second := e.PublishVideo(t, channel, "Kestrel hovering", "")
	third := e.PublishVideo(t, channel, "Kestrel diving", "")

	var once sync.Once
	e.Video.SetOnGet(func() {
		once.Do(func() {
			// The rebuild has started reading: hide a video it will read as
			// public, the way the event would arrive from the bus.
			e.Clock.Advance(time.Second)
			searchtest.Apply(t, e, videocontract.SubjectVisibilityChanged,
				&videocontract.VideoVisibilityChanged{
					VideoId: first.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
					OccurredAt: e.At(0),
				}, e.Service.OnVideoVisibilityChanged)
		})
	})

	_, err := e.Service.Reindex(t.Context(), nil, nil)
	require.NoError(t, err)
	_, err = e.Service.ReindexOnce(t.Context())
	require.NoError(t, err)

	assert.ElementsMatch(t, []uuid.UUID{second, third}, find(t, e, "kestrel"))
	assert.False(t, e.Indexed(t, first))
}

// A rebuild whose owner cannot answer fails, and leaves the live index as it
// was.
func TestReindexFailure(t *testing.T) {
	e := searchtest.New(t)
	video := e.PublishVideo(t, uuid.NewV7(), "Puffin", "")
	e.Video.Err = searchtest.ErrDown

	queued, err := e.Service.Reindex(t.Context(), nil, nil)
	require.NoError(t, err)
	_, err = e.Service.ReindexOnce(t.Context())
	assert.Error(t, err)

	state, _, reason := job(t, e, queued.ID)
	assert.Equal(t, "failed", state)
	assert.Contains(t, reason, "GetVideos")
	e.Video.Err = nil
	assert.Equal(t, []uuid.UUID{video}, find(t, e, "puffin"))
}

// A running rebuild that stops making progress is presumed dead with its
// process and failed, so it does not block the next one forever.
func TestStaleRebuildsAreFailed(t *testing.T) {
	e := searchtest.New(t)
	queued, err := e.Service.Reindex(t.Context(), nil, nil)
	require.NoError(t, err)
	_, err = e.DB.Exec(`update search.reindex_jobs set state = 'running', heartbeat_at = $2
		where id = $1`, queued.ID.String(), e.Clock.Now().Add(-time.Hour))
	require.NoError(t, err)

	ran, err := e.Service.ReindexOnce(t.Context())
	require.NoError(t, err)
	assert.False(t, ran)

	state, _, reason := job(t, e, queued.ID)
	assert.Equal(t, "failed", state)
	assert.Contains(t, reason, "interrupted")
}

// The worker runs a queued rebuild as soon as it is woken, and stops with
// its context.
func TestReindexWorker(t *testing.T) {
	e := searchtest.New(t)
	e.PublishVideo(t, uuid.NewV7(), "Wren", "")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		e.Service.RunReindexer(ctx)
		close(done)
	}()

	queued, err := e.Service.Reindex(t.Context(), nil, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		state, _, _ := job(t, e, queued.ID)
		return state == "completed"
	}, 5*time.Second, 20*time.Millisecond)

	cancel()
	<-done
}

// A rebuild cancelled mid-way, as on shutdown, is recorded as failed.
func TestReindexCancelled(t *testing.T) {
	e := searchtest.New(t)
	for range 3 {
		e.PublishVideo(t, uuid.NewV7(), "Robin", "")
	}

	ctx, cancel := context.WithCancel(t.Context())
	e.Video.SetOnGet(cancel)

	queued, err := e.Service.Reindex(t.Context(), nil, nil)
	require.NoError(t, err)
	_, err = e.Service.ReindexOnce(ctx)
	assert.Error(t, err)

	state, _, _ := job(t, e, queued.ID)
	assert.Equal(t, "failed", state)
}
