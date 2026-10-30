package services

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
	"unicode"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

// Suggestions reorders search completions towards a viewer's interests.
//
// This module holds no text but the fixed category list, so a completion is
// tied to an interest through the words configured for each category: a
// term scores the sum of the viewer's weights for every category it
// mentions. Channel affinities carry no text here and do not contribute.
// Terms that tie keep search's local order.
type Suggestions struct {
	config   recommendations.Config
	store    models.RankingReader
	metrics  *Metrics
	now      func() time.Time
	keywords map[uuid.UUID][]string
}

// NewSuggestions returns the suggestion ranker.
func NewSuggestions(
	config recommendations.Config,
	store models.RankingReader,
	metrics *Metrics,
	now func() time.Time,
) *Suggestions {
	kw := map[uuid.UUID][]string{}
	for _, c := range config.Categories {
		id, err := uuid.Parse(c.ID)
		if err != nil {
			continue
		}
		words := tokens(c.Label)
		for _, k := range c.Keywords {
			words = append(words, tokens(k)...)
		}
		kw[id] = words
	}

	return &Suggestions{config: config, store: store, metrics: metrics, now: now, keywords: kw}
}

// tokens splits text into lower-case words.
func tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// mentions reports whether a term names a category: a word of the term
// that is at least three letters and begins one of its words, or one of
// its words in full.
func mentions(term []string, words []string) bool {
	for _, t := range term {
		for _, w := range words {
			if t == w || (len(t) >= 3 && strings.HasPrefix(w, t)) {
				return true
			}
		}
	}

	return false
}

// Rank returns exactly terms, reordered. When the viewer's model cannot be
// read within the budget the local order is returned and the fallback
// counted: typeahead must degrade to a worse order, not a slower one.
func (s *Suggestions) Rank(ctx context.Context, viewer uuid.UUID, terms []string) []string {
	ctx, span := recommendations.Tracer.Start(ctx, "recommendations.RankSuggestions")
	defer span.End()
	started := time.Now()
	defer func() { s.metrics.SuggestDuration.Record(ctx, time.Since(started).Seconds()) }()

	out := slices.Clone(terms)
	if len(terms) < 2 {
		return out
	}

	budget, cancel := context.WithTimeout(ctx, s.config.Suggest.Budget)
	defer cancel()
	all, err := s.store.Signals(budget, []uuid.UUID{viewer}, s.now())
	if err != nil {
		s.metrics.SuggestFallbacks.Add(ctx, 1)
		return out
	}
	sig := all[viewer]
	if sig.Cold() {
		return out
	}

	scores := make(map[string]float64, len(terms))
	for _, term := range terms {
		words := tokens(term)
		for _, a := range sig.Categories {
			if mentions(words, s.keywords[a.ID]) {
				scores[term] += a.Weight
			}
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return cmp.Compare(scores[b], scores[a]) })

	return out
}
