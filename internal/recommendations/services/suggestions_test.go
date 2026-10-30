package services

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

func TestSuggestionsLeanTowardsTheViewersCategories(t *testing.T) {
	r := newReader()
	viewer := uuid.NewV7()
	r.signals[viewer] = &models.Signals{Categories: []models.Affinity{
		{ID: gaming, Weight: 1}, {ID: music, Weight: 0.4},
	}}
	s := NewSuggestions(testConfig(), r, NewMetrics(), fixed(epoch))

	terms := []string{"golang tutorial", "taylor swift concert", "minecraft speedrun", "gam"}
	got := s.Rank(t.Context(), viewer, terms)
	assert.Equal(
		t,
		[]string{"minecraft speedrun", "gam", "taylor swift concert", "golang tutorial"},
		got,
	)
	assert.Equal(
		t,
		[]string{"golang tutorial", "taylor swift concert", "minecraft speedrun", "gam"},
		terms,
		"the caller's slice is untouched",
	)
	assert.ElementsMatch(t, terms, got, "exactly the requested terms")
}

func TestSuggestionsKeepTheLocalOrder(t *testing.T) {
	r := newReader()
	viewer := uuid.NewV7()
	cfg := testConfig()
	cfg.Categories = append(cfg.Categories, recommendations.Category{ID: "not-a-uuid"})
	s := NewSuggestions(cfg, r, NewMetrics(), fixed(epoch))
	terms := []string{"b", "a song", "c"}

	assert.Equal(t, terms, s.Rank(t.Context(), viewer, terms), "a cold viewer")
	assert.Equal(t, []string{"x"}, s.Rank(t.Context(), viewer, []string{"x"}), "nothing to order")
	assert.Empty(t, s.Rank(t.Context(), viewer, nil))

	r.signalsErr = errors.New("down")
	assert.Equal(t, terms, s.Rank(t.Context(), viewer, terms), "unavailable signals")

	r.signalsErr = nil
	r.signals[viewer] = &models.Signals{Categories: []models.Affinity{{ID: music, Weight: 1}}}
	r.delay = 200 * time.Millisecond
	assert.Equal(t, terms, s.Rank(t.Context(), viewer, terms), "over budget")
	r.delay = 0
	assert.Equal(t, []string{"a song", "b", "c"}, s.Rank(t.Context(), viewer, terms))
}

func TestMentions(t *testing.T) {
	words := tokens("Science & Technology")
	assert.Equal(t, []string{"science", "technology"}, words)
	assert.True(t, mentions(tokens("tech news"), words), "a prefix of three letters")
	assert.False(t, mentions(tokens("te"), words), "too short to be a prefix")
	assert.True(t, mentions(tokens("science"), words))
	assert.False(t, mentions(tokens("cooking"), words))
}
