package services

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

type harness struct {
	reader   *reader
	profiles *profileStore
	rec      *Recommender
}

func newHarness() *harness {
	h := &harness{reader: newReader(), profiles: &profileStore{}}
	cfg := testConfig()
	h.rec = NewRecommender(cfg, h.reader, NewProfiles(h.profiles, cfg), NewMetrics(), fixed(epoch))

	return h
}

func ids(page *Page) []uuid.UUID {
	out := make([]uuid.UUID, len(page.Items))
	for i, it := range page.Items {
		out[i] = it.VideoID
	}

	return out
}

func TestHomeForAnonymousIsTheColdRanking(t *testing.T) {
	h := newHarness()
	popular := item(nil, nil, 72*time.Hour, 900_000)
	recent := item(nil, nil, time.Hour, 0)
	h.reader.trending["ZZ"] = []models.Candidate{
		{Item: popular, Sources: []models.Source{models.SourceTrending}, TrendingScore: 9},
	}
	h.reader.fresh = []models.Item{recent, popular}

	page, err := h.rec.Recommend(t.Context(), Request{Surface: models.SurfaceHome})
	require.NoError(t, err)
	assert.True(t, page.Cold)
	assert.Equal(t, "default", page.Profile)
	assert.Len(t, page.Items, 2)
	assert.Zero(t, h.reader.calls["Signals"], "an anonymous viewer has no model to read")
	assert.Zero(t, h.reader.calls["SubscriptionCandidates"])
	assert.Zero(t, h.reader.calls["AffinityCandidates"])
	assert.Zero(t, h.reader.calls["Filter"], "nothing to filter for nobody")
	for _, it := range page.Items {
		if it.VideoID == popular.VideoID {
			assert.Equal(
				t,
				models.SourceTrending,
				it.Source,
				"trending outranks fresh as an explanation",
			)
		} else {
			assert.Equal(t, models.SourceFresh, it.Source)
		}
	}
	assert.Equal(t, []any{"ZZ", (*uuid.UUID)(nil)}, h.reader.lastArgs["TrendingCandidates"])
}

func TestHomeForAWarmViewerUsesEverySource(t *testing.T) {
	h := newHarness()
	viewer, liked := uuid.NewV7(), uuid.NewV7()
	h.reader.signals[viewer] = &models.Signals{
		ViewerID:   viewer,
		Region:     "GB",
		Categories: []models.Affinity{{ID: music, Weight: 1}},
		Channels:   []models.Affinity{{ID: liked, Weight: 1}},
	}
	fromLiked := item(&liked, ptr(music), 10*time.Hour, 0)
	fromNobody := item(nil, nil, 10*time.Hour, 0)
	h.reader.subscriptions = []models.Item{fromLiked}
	h.reader.affinity = []models.Item{fromLiked}
	h.reader.fresh = []models.Item{fromNobody}

	page, err := h.rec.Recommend(t.Context(), Request{Surface: models.SurfaceHome, Viewer: &viewer})
	require.NoError(t, err)
	assert.False(t, page.Cold)
	require.Equal(t, []uuid.UUID{fromLiked.VideoID, fromNobody.VideoID}, ids(page),
		"affinity puts the viewer's interest first")
	assert.Equal(t, models.SourceSubscriptions, page.Items[0].Source)
	assert.Equal(
		t,
		[]any{[]uuid.UUID{music}, []uuid.UUID{liked}},
		h.reader.lastArgs["AffinityCandidates"],
	)
	assert.Equal(
		t,
		2,
		h.reader.calls["TrendingCandidates"],
		"GB has no snapshot, so the global one",
	)
	assert.Equal(t, []any{"ZZ", (*uuid.UUID)(nil)}, h.reader.lastArgs["TrendingCandidates"])
	watched := h.reader.lastArgs["Filter"][0].(*time.Time)
	require.NotNil(t, watched, "home drops what the viewer watched")
	assert.Equal(t, epoch.Add(-30*24*time.Hour), *watched)
}

func TestSuppressionsAndWatchedAreRemovedAtTheEnd(t *testing.T) {
	h := newHarness()
	viewer, banned := uuid.NewV7(), uuid.NewV7()
	keep := item(nil, nil, time.Hour, 0)
	suppressed := item(nil, nil, time.Hour, 0)
	fromBanned := item(&banned, nil, time.Hour, 0)
	seen := item(nil, nil, time.Hour, 0)
	h.reader.fresh = []models.Item{keep, suppressed, fromBanned, seen}
	h.reader.filter.SuppressedVideos[suppressed.VideoID] = true
	h.reader.filter.SuppressedChannels[banned] = true
	h.reader.filter.Watched[seen.VideoID] = true

	page, err := h.rec.Recommend(
		t.Context(),
		Request{Surface: models.SurfaceHome, Viewer: &viewer, Limit: 1},
	)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{keep.VideoID}, ids(page), "the page is still full")
	assert.Empty(t, page.NextCursor, "and there is nothing after it")
}

func TestPagingWalksTheWholeRankingOnce(t *testing.T) {
	h := newHarness()
	channels := []uuid.UUID{uuid.NewV7(), uuid.NewV7(), uuid.NewV7()}
	for i := range 25 {
		h.reader.fresh = append(
			h.reader.fresh,
			item(&channels[i%3], nil, time.Duration(i)*time.Hour, int64(i*100)),
		)
	}

	seen := map[uuid.UUID]bool{}
	var cursor string
	pages := 0
	for {
		page, err := h.rec.Recommend(
			t.Context(),
			Request{Surface: models.SurfaceHome, Cursor: cursor, Limit: 7},
		)
		require.NoError(t, err)
		pages++
		for i, it := range page.Items {
			assert.False(t, seen[it.VideoID], "no repeats")
			seen[it.VideoID] = true
			if i > 0 {
				assert.LessOrEqual(t, it.Score, page.Items[i-1].Score)
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Len(t, seen, 25, "no skips")
	assert.Equal(t, 4, pages)

	_, err := h.rec.Recommend(t.Context(), Request{Surface: models.SurfaceHome, Cursor: "%%%"})
	assert.ErrorIs(t, err, models.ErrInvalid)
}

func TestSubscriptionsAreNewestFirst(t *testing.T) {
	h := newHarness()
	viewer, channel := uuid.NewV7(), uuid.NewV7()
	older := item(&channel, nil, 50*time.Hour, 1_000_000)
	newer := item(&channel, nil, time.Hour, 0)
	h.reader.subscriptions = []models.Item{older, newer}

	page, err := h.rec.Recommend(
		t.Context(),
		Request{Surface: models.SurfaceSubscriptions, Viewer: &viewer},
	)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{newer.VideoID, older.VideoID}, ids(page),
		"popularity and diversity play no part")
	assert.Nil(t, h.reader.lastArgs["Filter"][0], "watched videos stay on the subscriptions page")

	anon, err := h.rec.Recommend(t.Context(), Request{Surface: models.SurfaceSubscriptions})
	require.NoError(t, err)
	assert.Empty(t, anon.Items)
}

func TestTrendingKeepsTheSnapshotOrder(t *testing.T) {
	h := newHarness()
	a, b := item(nil, nil, 100*time.Hour, 0), item(nil, nil, time.Hour, 1_000_000)
	h.reader.trending["DE/"+music.String()] = []models.Candidate{
		{Item: a, Sources: []models.Source{models.SourceTrending}, TrendingScore: 5},
		{Item: b, Sources: []models.Source{models.SourceTrending}, TrendingScore: 2},
	}
	page, err := h.rec.Recommend(t.Context(), Request{
		Surface: models.SurfaceTrending, Region: "de", Category: &music,
	})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{a.VideoID, b.VideoID}, ids(page))
	assert.InDelta(t, 5, page.Items[0].Score, 0)
	assert.Equal(t, 1, h.reader.calls["TrendingCandidates"])

	h.reader.calls = map[string]int{}
	empty, err := h.rec.Recommend(
		t.Context(),
		Request{Surface: models.SurfaceTrending, Region: "US"},
	)
	require.NoError(t, err)
	assert.Empty(t, empty.Items)
	assert.Equal(t, 2, h.reader.calls["TrendingCandidates"], "falls back to the global snapshot")
}

func TestRelatedUsesCovisitationAndTheSeedCategory(t *testing.T) {
	h := newHarness()
	seed := item(nil, ptr(gaming), time.Hour, 0)
	h.reader.items[seed.VideoID] = seed
	strong := item(nil, nil, 200*time.Hour, 0)
	weak := item(nil, nil, 200*time.Hour, 0)
	h.reader.covisited[seed.VideoID] = []models.Candidate{
		{Item: strong, Sources: []models.Source{models.SourceCovisitation}, Covisitation: 10},
		{Item: weak, Sources: []models.Source{models.SourceCovisitation}, Covisitation: 1},
	}
	h.reader.fresh = []models.Item{seed}

	page, err := h.rec.Recommend(
		t.Context(),
		Request{Surface: models.SurfaceRelated, Seed: &seed.VideoID},
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		[]uuid.UUID{strong.VideoID, weak.VideoID},
		ids(page),
		"the seed itself is excluded",
	)
	assert.Equal(t, models.SourceCovisitation, page.Items[0].Source)
	assert.Equal(t, []any{ptr(gaming)}, h.reader.lastArgs["FreshCandidates"])

	unknown := uuid.NewV7()
	page, err = h.rec.Recommend(
		t.Context(),
		Request{Surface: models.SurfaceRelated, Seed: &unknown},
	)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{seed.VideoID}, ids(page), "an unknown seed still gets a page")
	assert.Equal(t, []any{(*uuid.UUID)(nil)}, h.reader.lastArgs["FreshCandidates"])
}

func TestRecommendErrors(t *testing.T) {
	boom := errors.New("boom")

	h := newHarness()
	_, err := h.rec.Recommend(t.Context(), Request{Surface: 99})
	require.ErrorIs(t, err, models.ErrInvalid)

	h.reader.err = boom
	for _, s := range []models.Surface{models.SurfaceHome, models.SurfaceTrending, models.SurfaceRelated} {
		seed := uuid.NewV7()
		_, err := h.rec.Recommend(t.Context(), Request{Surface: s, Seed: &seed})
		require.ErrorIs(t, err, boom, s)
	}
	viewer := uuid.NewV7()
	_, err = h.rec.Recommend(
		t.Context(),
		Request{Surface: models.SurfaceSubscriptions, Viewer: &viewer},
	)
	require.ErrorIs(t, err, boom, "signals")

	h = newHarness()
	h.reader.fresh = []models.Item{item(nil, nil, 0, 0)}
	h.reader.signalsErr = nil
	h.profiles.err = boom
	_, err = h.rec.Recommend(t.Context(), Request{Surface: models.SurfaceHome})
	require.ErrorIs(t, err, boom, "profiles")
	_, err = h.rec.Explain(t.Context(), uuid.NewV7(), nil)
	require.Error(t, err)

	h = newHarness()
	h.reader.fresh = []models.Item{item(nil, nil, 0, 0)}
	h.reader.subscriptions = h.reader.fresh
	sub := func() error {
		_, err := h.rec.Recommend(
			t.Context(),
			Request{Surface: models.SurfaceSubscriptions, Viewer: &viewer},
		)
		return err
	}
	require.NoError(t, sub())
	h.reader.err = boom
	assert.ErrorIs(t, sub(), boom)
}

func TestExplain(t *testing.T) {
	h := newHarness()
	viewer, channel := uuid.NewV7(), uuid.NewV7()
	it := item(&channel, ptr(music), 48*time.Hour, 0)
	h.reader.items[it.VideoID] = it
	h.reader.fresh = []models.Item{it}
	h.reader.signals[viewer] = &models.Signals{
		Categories: []models.Affinity{{ID: music, Weight: 1}},
	}
	h.reader.filter.SuppressedChannels[channel] = true
	h.reader.filter.Watched[it.VideoID] = true

	ex, err := h.rec.Explain(t.Context(), it.VideoID, &viewer)
	require.NoError(t, err)
	assert.Equal(t, "default", ex.Profile)
	assert.Equal(t, []models.Source{models.SourceFresh}, ex.Sources)
	assert.InDelta(t, 0.5, ex.Components.Recency, 1e-12)
	assert.InDelta(t, 0.5, ex.Components.Affinity, 1e-12)
	assert.InDelta(t, 0, ex.Weights.Covisitation, 0, "no seed on home")
	assert.InDelta(t, 0.5*1+0.5*2, ex.Score, 1e-9)
	assert.True(t, ex.Suppressed)
	assert.True(t, ex.AlreadyWatched)
	assert.False(t, ex.Cold)

	cold, err := h.rec.Explain(t.Context(), it.VideoID, nil)
	require.NoError(t, err)
	assert.True(t, cold.Cold)
	assert.False(t, cold.Suppressed)

	h.reader.fresh = nil
	unsourced, err := h.rec.Explain(t.Context(), it.VideoID, nil)
	require.NoError(t, err)
	assert.Empty(t, unsourced.Sources, "no generator would propose it")

	_, err = h.rec.Explain(t.Context(), uuid.NewV7(), nil)
	assert.ErrorIs(t, err, models.ErrNotFound)
}

func TestExplainPropagatesStoreErrors(t *testing.T) {
	h := newHarness()
	viewer := uuid.NewV7()
	it := item(nil, nil, 0, 0)
	h.reader.items[it.VideoID] = it
	h.reader.signalsErr = errors.New("signals")
	_, err := h.rec.Explain(t.Context(), it.VideoID, &viewer)
	require.Error(t, err)

	h.reader.signalsErr = nil
	h.reader.err = errors.New("down")
	_, err = h.rec.Explain(t.Context(), it.VideoID, &viewer)
	require.Error(t, err)
}

// failingFilter fails only the final filter, to show it is not swallowed.
type failingFilter struct{ *reader }

func (f failingFilter) Filter(
	context.Context,
	uuid.UUID,
	[]uuid.UUID,
	*time.Time,
) (models.Filter, error) {
	return models.Filter{}, errors.New("filter")
}

func TestFilterFailureFailsThePage(t *testing.T) {
	r := newReader()
	r.fresh = []models.Item{item(nil, nil, 0, 0)}
	r.items[r.fresh[0].VideoID] = r.fresh[0]
	cfg := testConfig()
	rec := NewRecommender(
		cfg,
		failingFilter{r},
		NewProfiles(&profileStore{}, cfg),
		NewMetrics(),
		fixed(epoch),
	)
	viewer := uuid.NewV7()
	_, err := rec.Recommend(t.Context(), Request{Surface: models.SurfaceHome, Viewer: &viewer})
	require.Error(t, err)
	_, err = rec.Explain(t.Context(), r.fresh[0].VideoID, &viewer)
	require.Error(t, err)
}

func TestProfiles(t *testing.T) {
	store := &profileStore{}
	cfg := testConfig()
	p := NewProfiles(store, cfg)

	active, err := p.Active(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "default", active.Name)
	_, err = p.List(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, store.syncs, "synchronised once")

	_, err = p.Activate(t.Context(), "missing")
	require.ErrorIs(t, err, models.ErrNotFound)
	// Nothing is active now; the configured profile stands in.
	active, err = p.Active(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "default", active.Name)

	failing := NewProfiles(&profileStore{err: errors.New("down")}, cfg)
	_, err = failing.Activate(t.Context(), "default")
	require.Error(t, err)
	_, err = failing.Active(t.Context())
	require.Error(t, err)
}
