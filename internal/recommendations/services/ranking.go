package services

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

// The scoring pass is pure: the same candidates, signals, weights and clock
// always give the same page, which is what makes a ranking explainable and
// testable. Every term is in [0, 1] before its weight is applied.

// Components are the raw terms of one candidate's score.
type Components struct {
	// Recency halves every RecencyHalfLife of age.
	Recency float64
	// Popularity is lifetime engagement on a log scale, saturating at the
	// configured ceiling.
	Popularity float64
	// Affinity is the mean of the viewer's normalised interest in the
	// video's category and in its channel; zero for a cold viewer.
	Affinity float64
	// Covisitation is the co-watch strength with the seed, against the
	// strongest; zero off the related surface.
	Covisitation float64
	// Diversity is minus the number of items from the same channel already
	// ranked above this one.
	Diversity float64
}

// Weighted is the score the components make under w, diversity included.
func (c Components) Weighted(w models.Weights) float64 {
	return w.Recency*c.Recency + w.Popularity*c.Popularity + w.Affinity*c.Affinity +
		w.Covisitation*c.Covisitation + w.DiversityPenalty*c.Diversity
}

// Scorer computes the terms. Now is fixed per request — and carried in the
// cursor — so every page of one feed is scored against the same instant.
type Scorer struct {
	RecencyHalfLife   time.Duration
	PopularityCeiling int64
	Now               time.Time
}

// Recency is the recency term for a publication time.
func (s Scorer) Recency(published time.Time) float64 {
	age := s.Now.Sub(published)
	if age <= 0 {
		return 1
	}

	return math.Exp2(-age.Hours() / s.RecencyHalfLife.Hours())
}

// Popularity is the popularity term for an item.
func (s Scorer) Popularity(it *models.Item) float64 {
	engagement := max(it.Views+it.Likes-it.Dislikes, 0)
	ceiling := math.Log1p(float64(max(s.PopularityCeiling, 1)))

	return min(math.Log1p(float64(engagement))/ceiling, 1)
}

// Components computes every term but diversity, which depends on the
// candidates ranked above.
func (s Scorer) Components(c *models.Candidate, sig *models.Signals) Components {
	return Components{
		Recency:      s.Recency(c.PublishedAt),
		Popularity:   s.Popularity(&c.Item),
		Affinity:     (sig.CategoryWeight(c.CategoryID) + sig.ChannelWeight(c.ChannelID)) / 2,
		Covisitation: c.Covisitation,
	}
}

// Scored is a candidate with its final score.
type Scored struct {
	models.Candidate
	Components Components
	Score      float64
}

// compareIDs orders UUIDs by their bytes.
func compareIDs(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }

// before reports whether a ranks above b: higher score first, then the
// higher id, so the order is total and every page boundary is exact.
func before(aScore float64, aID uuid.UUID, bScore float64, bID uuid.UUID) bool {
	if aScore != bScore {
		return aScore > bScore
	}

	return compareIDs(aID, bID) > 0
}

// Rank scores candidates under w and orders them. With a diversity penalty,
// it picks greedily: each step takes the best candidate after subtracting
// the penalty once per item already ranked from its channel. A pick only
// ever lowers the scores left, so the sequence of final scores never rises,
// and a cursor over (score, id) is exact. The penalty counts the whole
// ranked list rather than resetting per page, which is what keeps that true
// across pages.
func Rank(cands []models.Candidate, sig *models.Signals, w models.Weights, s Scorer) []Scored {
	pending := make([]Scored, len(cands))
	for i := range cands {
		comp := s.Components(&cands[i], sig)
		pending[i] = Scored{Candidate: cands[i], Components: comp, Score: comp.Weighted(w)}
	}
	slices.SortFunc(pending, func(a, b Scored) int {
		if before(a.Score, a.VideoID, b.Score, b.VideoID) {
			return -1
		}

		return 1
	})
	if w.DiversityPenalty == 0 {
		return pending
	}

	// Within a channel the base order never changes, so each channel is a
	// queue and a step compares only the queue heads.
	type queue struct {
		items []Scored
		seen  int
	}
	var order []*queue
	byChannel := map[uuid.UUID]*queue{}
	for _, it := range pending {
		key := it.VideoID
		if it.ChannelID != nil {
			key = *it.ChannelID
		}
		q, ok := byChannel[key]
		if !ok {
			q = &queue{}
			byChannel[key] = q
			order = append(order, q)
		}
		q.items = append(q.items, it)
	}

	out := make([]Scored, 0, len(pending))
	for len(out) < len(pending) {
		var best *queue
		bestScore := 0.0
		for _, q := range order {
			if len(q.items) == 0 {
				continue
			}
			head := q.items[0]
			score := head.Score - w.DiversityPenalty*float64(q.seen)
			if best == nil || before(score, head.VideoID, bestScore, best.items[0].VideoID) {
				best, bestScore = q, score
			}
		}
		pick := best.items[0]
		best.items = best.items[1:]
		pick.Components.Diversity = -float64(best.seen)
		pick.Score = bestScore
		best.seen++
		out = append(out, pick)
	}

	return out
}

// Cursor marks where a page ended: the ranking instant every page of the
// feed is scored at, and the last item's score and id.
type Cursor struct {
	At      time.Time
	Score   float64
	VideoID uuid.UUID
}

// Encode is the opaque base64url form handed to callers.
func (c Cursor) Encode() string {
	raw := strconv.FormatInt(c.At.UnixNano(), 10) + "|" +
		strconv.FormatFloat(c.Score, 'g', -1, 64) + "|" + c.VideoID.String()

	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeCursor parses a cursor this module issued.
func DecodeCursor(s string) (*Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("%w: cursor is not base64url", models.ErrInvalid)
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: cursor is malformed", models.ErrInvalid)
	}
	nanos, err1 := strconv.ParseInt(parts[0], 10, 64)
	score, err2 := strconv.ParseFloat(parts[1], 64)
	id, err3 := uuid.Parse(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, fmt.Errorf("%w: cursor is malformed", models.ErrInvalid)
	}

	return &Cursor{At: time.Unix(0, nanos).UTC(), Score: score, VideoID: id}, nil
}

// After reports whether an item ranks below the cursor.
func (c *Cursor) After(score float64, id uuid.UUID) bool {
	return c == nil || before(c.Score, c.VideoID, score, id)
}

// Merge combines candidates from several sources, keeping one per video
// with every source that proposed it and the strongest signals any of them
// carried. The result is in a deterministic order.
func Merge(lists ...[]models.Candidate) []models.Candidate {
	byID := map[uuid.UUID]int{}
	var out []models.Candidate
	for _, list := range lists {
		for _, c := range list {
			i, ok := byID[c.VideoID]
			if !ok {
				byID[c.VideoID] = len(out)
				c.Sources = slices.Clone(c.Sources)
				out = append(out, c)

				continue
			}
			m := &out[i]
			for _, s := range c.Sources {
				if !m.HasSource(s) {
					m.Sources = append(m.Sources, s)
				}
			}
			m.Covisitation = max(m.Covisitation, c.Covisitation)
			m.TrendingScore = max(m.TrendingScore, c.TrendingScore)
		}
	}
	for i := range out {
		slices.Sort(out[i].Sources)
	}
	slices.SortFunc(
		out,
		func(a, b models.Candidate) int { return compareIDs(a.VideoID, b.VideoID) },
	)

	return out
}

// candidates wraps items from one source.
func candidates(items []models.Item, source models.Source) []models.Candidate {
	out := make([]models.Candidate, len(items))
	for i, it := range items {
		out[i] = models.Candidate{Item: it, Sources: []models.Source{source}}
	}

	return out
}

// sourcePriority is the order in which a page attributes an item proposed
// by several sources: the most specific explanation wins.
var sourcePriority = []models.Source{
	models.SourceCovisitation,
	models.SourceSubscriptions,
	models.SourceAffinity,
	models.SourceTrending,
	models.SourceFresh,
}

// Primary is the source a page attributes a candidate to.
func Primary(c *models.Candidate) models.Source {
	for _, s := range sourcePriority {
		if c.HasSource(s) {
			return s
		}
	}

	return 0
}

// normaliseCovisitation scales raw co-watch counts against the strongest.
func normaliseCovisitation(list []models.Candidate) {
	top := 0.0
	for _, c := range list {
		top = max(top, c.Covisitation)
	}
	if top == 0 {
		return
	}
	for i := range list {
		list[i].Covisitation /= top
	}
}

// byTrendingScore orders a snapshot's candidates as the snapshot does.
func byTrendingScore(list []Scored) {
	slices.SortStableFunc(list, func(a, b Scored) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}

		return compareIDs(b.VideoID, a.VideoID)
	})
}
