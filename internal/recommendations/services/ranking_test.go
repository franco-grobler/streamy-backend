package services

import (
	"math"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

func scorer() Scorer {
	return Scorer{RecencyHalfLife: 48 * time.Hour, PopularityCeiling: 1_000_000, Now: epoch}
}

func TestScorerTerms(t *testing.T) {
	s := scorer()
	assert.InDelta(t, 1, s.Recency(epoch), 1e-12)
	assert.InDelta(t, 1, s.Recency(epoch.Add(time.Hour)), 1e-12, "a future time is brand new")
	assert.InDelta(t, 0.5, s.Recency(epoch.Add(-48*time.Hour)), 1e-12)
	assert.InDelta(t, 0.25, s.Recency(epoch.Add(-96*time.Hour)), 1e-12)

	assert.InDelta(t, 0, s.Popularity(&models.Item{}), 1e-12)
	assert.InDelta(t, 0, s.Popularity(&models.Item{Views: 1, Dislikes: 5}), 1e-12, "never negative")
	assert.InDelta(t, 1, s.Popularity(&models.Item{Views: 1_000_000}), 1e-12)
	assert.InDelta(t, 1, s.Popularity(&models.Item{Views: 1e9}), 1e-12, "saturates")
	half := s.Popularity(&models.Item{Views: 999})
	assert.InDelta(t, math.Log1p(999)/math.Log1p(1e6), half, 1e-12)

	zero := Scorer{RecencyHalfLife: time.Hour, PopularityCeiling: 0, Now: epoch}
	assert.InDelta(
		t,
		1,
		zero.Popularity(&models.Item{Views: 10}),
		1e-12,
		"a zero ceiling saturates",
	)

	channel := uuid.NewV7()
	sig := &models.Signals{
		Categories: []models.Affinity{{ID: music, Weight: 1}},
		Channels:   []models.Affinity{{ID: channel, Weight: 0.5}},
	}
	c := models.Candidate{Item: item(&channel, ptr(music), 0, 0), Covisitation: 0.4}
	comp := s.Components(&c, sig)
	assert.InDelta(t, 0.75, comp.Affinity, 1e-12)
	assert.InDelta(t, 0.4, comp.Covisitation, 1e-12)
	assert.InDelta(t, 0, s.Components(&c, nil).Affinity, 1e-12, "a cold viewer has no affinity")

	w := models.Weights{
		Recency:          1,
		Popularity:       2,
		Affinity:         3,
		Covisitation:     4,
		DiversityPenalty: 0.5,
	}
	assert.InDelta(t, 1+0+2.25+1.6, comp.Weighted(w), 1e-9)
	comp.Diversity = -2
	assert.InDelta(t, 1+0+2.25+1.6-1, comp.Weighted(w), 1e-9)
}

func TestRankOrdersByScoreThenID(t *testing.T) {
	a, b := item(nil, nil, 0, 10), item(nil, nil, 0, 10)
	old := item(nil, nil, 96*time.Hour, 10)
	out := Rank([]models.Candidate{{Item: old}, {Item: a}, {Item: b}}, nil,
		models.Weights{Recency: 1}, scorer())
	require.Len(t, out, 3)
	// a and b tie; the higher id ranks first.
	first, second := a, b
	if compareIDs(a.VideoID, b.VideoID) < 0 {
		first, second = b, a
	}
	assert.Equal(t, []uuid.UUID{first.VideoID, second.VideoID, old.VideoID},
		[]uuid.UUID{out[0].VideoID, out[1].VideoID, out[2].VideoID})
	assert.InDelta(t, 0.25, out[2].Score, 1e-12)
}

func TestRankDiversifiesByChannel(t *testing.T) {
	loud, quiet := uuid.NewV7(), uuid.NewV7()
	var cands []models.Candidate
	for i := range 4 {
		cands = append(
			cands,
			models.Candidate{Item: item(&loud, nil, time.Duration(i)*time.Hour, 0)},
		)
	}
	other := item(&quiet, nil, 20*time.Hour, 0)
	orphan := item(nil, nil, 30*time.Hour, 0)
	cands = append(cands, models.Candidate{Item: other}, models.Candidate{Item: orphan})

	w := models.Weights{Recency: 1, DiversityPenalty: 0.3}
	out := Rank(cands, nil, w, scorer())
	require.Len(t, out, 6)

	// Without the penalty the loud channel would take the first four slots.
	assert.Equal(t, loud, *out[0].ChannelID)
	assert.Equal(t, other.VideoID, out[1].VideoID, "the second slot goes to another channel")
	for i := 1; i < len(out); i++ {
		assert.LessOrEqual(t, out[i].Score, out[i-1].Score, "final scores never rise")
	}
	counts := map[uuid.UUID]int{}
	for _, s := range out {
		if s.ChannelID == nil {
			assert.InDelta(t, 0, s.Components.Diversity, 0)
			continue
		}
		assert.InDelta(t, -float64(counts[*s.ChannelID]), s.Components.Diversity, 0)
		counts[*s.ChannelID]++
	}

	again := Rank(cands, nil, w, scorer())
	for i := range out {
		assert.Equal(t, out[i].VideoID, again[i].VideoID, "deterministic")
	}
	assert.Empty(t, Rank(nil, nil, w, scorer()))
}

func TestCursorRoundTrip(t *testing.T) {
	id := uuid.NewV7()
	c := Cursor{At: epoch, Score: 0.1 + 0.2, VideoID: id}
	got, err := DecodeCursor(c.Encode())
	require.NoError(t, err)
	assert.Equal(t, c.At, got.At)
	assert.Equal(
		t,
		c.Score,
		got.Score,
		"exact, not rounded",
	) //nolint:testifylint // Exactness is the point.
	assert.Equal(t, id, got.VideoID)

	assert.True(t, got.After(0.2, id))
	assert.False(t, got.After(0.5, id))
	var nilCursor *Cursor
	assert.True(t, nilCursor.After(1, id))

	for _, bad := range []string{"!!", "YQ", Cursor{}.Encode()[:4], "MXwyfHg"} {
		_, err := DecodeCursor(bad)
		assert.ErrorIs(t, err, models.ErrInvalid, bad)
	}
}

func TestMergeKeepsEverySource(t *testing.T) {
	shared := item(nil, nil, 0, 0)
	only := item(nil, nil, 0, 0)
	merged := Merge(
		[]models.Candidate{{Item: shared, Sources: []models.Source{models.SourceFresh}}},
		[]models.Candidate{
			{Item: shared, Sources: []models.Source{models.SourceTrending}, TrendingScore: 3},
			{Item: only, Sources: []models.Source{models.SourceAffinity}},
		},
		[]models.Candidate{
			{Item: shared, Sources: []models.Source{models.SourceTrending}, Covisitation: 0.5},
		},
	)
	require.Len(t, merged, 2)
	i := 0
	if merged[1].VideoID == shared.VideoID {
		i = 1
	}
	assert.Equal(t, []models.Source{models.SourceTrending, models.SourceFresh}, merged[i].Sources)
	assert.InDelta(t, 3, merged[i].TrendingScore, 0)
	assert.InDelta(t, 0.5, merged[i].Covisitation, 0)
	assert.Equal(t, models.SourceTrending, Primary(&merged[i]))
	assert.Equal(t, models.Source(0), Primary(&models.Candidate{}))
}

func TestSourceNames(t *testing.T) {
	for s, name := range map[models.Source]string{
		models.SourceSubscriptions: "subscriptions", models.SourceTrending: "trending",
		models.SourceCovisitation: "covisitation", models.SourceAffinity: "affinity",
		models.SourceFresh: "fresh", 0: "unspecified",
	} {
		assert.Equal(t, name, s.String())
	}
	for s, name := range map[models.Surface]string{
		models.SurfaceHome: "home", models.SurfaceSubscriptions: "subscriptions",
		models.SurfaceTrending: "trending", models.SurfaceRelated: "related", 0: "unspecified",
	} {
		assert.Equal(t, name, surfaceName(s))
	}
}

func TestFilterAndSignalsHelpers(t *testing.T) {
	channel := uuid.NewV7()
	it := item(&channel, nil, 0, 0)
	f := models.Filter{
		SuppressedVideos: map[uuid.UUID]bool{}, SuppressedChannels: map[uuid.UUID]bool{},
		Watched: map[uuid.UUID]bool{},
	}
	assert.False(t, f.Removes(&it))
	f.SuppressedChannels[channel] = true
	assert.True(t, f.Removes(&it))
	orphan := item(nil, nil, 0, 0)
	assert.False(t, f.Removes(&orphan))
	f.Watched[orphan.VideoID] = true
	assert.True(t, f.Removes(&orphan))

	var cold *models.Signals
	assert.True(t, cold.Cold())
	assert.InDelta(t, 0, cold.ChannelWeight(&channel), 0)
	warm := &models.Signals{Channels: []models.Affinity{{ID: channel, Weight: 0.7}}}
	assert.False(t, warm.Cold())
	assert.InDelta(t, 0.7, warm.ChannelWeight(&channel), 0)
	assert.InDelta(t, 0, warm.ChannelWeight(nil), 0)
	assert.InDelta(t, 0, warm.CategoryWeight(&channel), 0)
	assert.True(
		t,
		(&models.Candidate{Sources: []models.Source{models.SourceFresh}}).HasSource(
			models.SourceFresh,
		),
	)
}

func TestNormalise(t *testing.T) {
	a, b, c := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	out := normalise([]models.Affinity{{ID: a, Weight: 1}, {ID: b, Weight: 4}, {ID: c, Weight: 4}})
	require.Len(t, out, 3)
	assert.InDelta(t, 1, out[0].Weight, 0)
	assert.InDelta(t, 0.25, out[2].Weight, 0)
	assert.Equal(t, a, out[2].ID)
	assert.Equal(t, -1, compareIDs(out[0].ID, out[1].ID), "ties by id")
	assert.Nil(t, normalise(nil))

	list := []models.Candidate{{Covisitation: 2}, {Covisitation: 8}}
	normaliseCovisitation(list)
	assert.InDelta(t, 0.25, list[0].Covisitation, 0)
	zero := []models.Candidate{{}}
	normaliseCovisitation(zero)
	assert.InDelta(t, 0, zero[0].Covisitation, 0)
}

func BenchmarkRank(b *testing.B) {
	for _, n := range []int{100, 1000} {
		channels := make([]uuid.UUID, 20)
		for i := range channels {
			channels[i] = uuid.NewV7()
		}
		cands := make([]models.Candidate, n)
		for i := range cands {
			cands[i] = models.Candidate{
				Item: item(&channels[i%20], nil, time.Duration(i)*time.Minute, int64(i)),
			}
		}
		w := models.Weights{Recency: 1, Popularity: 1, DiversityPenalty: 0.3}
		b.Run(time.Duration(n).String(), func(b *testing.B) {
			for b.Loop() {
				Rank(cands, nil, w, scorer())
			}
		})
	}
}
