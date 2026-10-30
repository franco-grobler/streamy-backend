package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

// Request asks for one page of a surface.
type Request struct {
	Surface  models.Surface
	Viewer   *uuid.UUID
	Seed     *uuid.UUID
	Region   string
	Category *uuid.UUID
	Cursor   string
	Limit    int
}

// RankedItem is one entry on a page.
type RankedItem struct {
	VideoID uuid.UUID
	Score   float64
	Source  models.Source
}

// Page is one ranked page, best first.
type Page struct {
	Items      []RankedItem
	NextCursor string
	Cold       bool
	Profile    string
}

// Recommender is the online half: candidates, merge, score, diversify,
// filter, page.
type Recommender struct {
	config   recommendations.Config
	store    models.RankingReader
	profiles *Profiles
	metrics  *Metrics
	now      func() time.Time
}

// NewRecommender returns the recommender.
func NewRecommender(
	config recommendations.Config,
	store models.RankingReader,
	profiles *Profiles,
	metrics *Metrics,
	now func() time.Time,
) *Recommender {
	return &Recommender{
		config:   config,
		store:    store,
		profiles: profiles,
		metrics:  metrics,
		now:      now,
	}
}

// signals reads one viewer's model; an anonymous viewer has none.
func (r *Recommender) signals(
	ctx context.Context,
	viewer *uuid.UUID,
	now time.Time,
) (*models.Signals, error) {
	if viewer == nil {
		return nil, nil
	}
	all, err := r.store.Signals(ctx, []uuid.UUID{*viewer}, now)
	if err != nil {
		return nil, err
	}

	return all[*viewer], nil
}

// region picks the trending snapshot: the one asked for, the viewer's own,
// or the global one.
func (r *Recommender) region(req Request, sig *models.Signals) string {
	switch {
	case req.Region != "":
		return strings.ToUpper(req.Region)
	case sig != nil && sig.Region != "":
		return sig.Region
	default:
		return r.config.Trending.GlobalRegion
	}
}

// timed runs one candidate source under a span and records its cost.
func timed[T any](
	ctx context.Context, r *Recommender, source models.Source, fn func(context.Context) (T, error),
) (T, error) {
	ctx, span := recommendations.Tracer.Start(ctx, "recommendations.candidates."+source.String())
	defer span.End()
	started := time.Now()
	out, err := fn(ctx)
	r.metrics.CandidatesDuration.Record(ctx, time.Since(started).Seconds(),
		metric.WithAttributes(attribute.String("source", source.String())))

	return out, err
}

// trending reads the snapshot for the region, falling back to the global
// one when the region has none.
func (r *Recommender) trending(
	ctx context.Context, region string, category *uuid.UUID, limit int,
) ([]models.Candidate, error) {
	return timed(
		ctx,
		r,
		models.SourceTrending,
		func(ctx context.Context) ([]models.Candidate, error) {
			list, ok, err := r.store.TrendingCandidates(ctx, region, category, limit)
			if err != nil || ok || region == r.config.Trending.GlobalRegion {
				return list, err
			}
			list, _, err = r.store.TrendingCandidates(
				ctx,
				r.config.Trending.GlobalRegion,
				category,
				limit,
			)

			return list, err
		},
	)
}

func (r *Recommender) fresh(
	ctx context.Context, category *uuid.UUID, since time.Time, limit int,
) ([]models.Candidate, error) {
	return timed(ctx, r, models.SourceFresh, func(ctx context.Context) ([]models.Candidate, error) {
		items, err := r.store.FreshCandidates(ctx, category, since, limit)

		return candidates(items, models.SourceFresh), err
	})
}

func (r *Recommender) subscriptions(
	ctx context.Context, viewer uuid.UUID, since time.Time, limit int,
) ([]models.Candidate, error) {
	return timed(
		ctx,
		r,
		models.SourceSubscriptions,
		func(ctx context.Context) ([]models.Candidate, error) {
			items, err := r.store.SubscriptionCandidates(ctx, viewer, since, limit)

			return candidates(items, models.SourceSubscriptions), err
		},
	)
}

func (r *Recommender) affinity(
	ctx context.Context, sig *models.Signals, since time.Time, limit int,
) ([]models.Candidate, error) {
	k := r.config.Ranking.AffinityTopK
	ids := func(list []models.Affinity) []uuid.UUID {
		out := make([]uuid.UUID, 0, k)
		for _, a := range list[:min(k, len(list))] {
			out = append(out, a.ID)
		}

		return out
	}

	return timed(
		ctx,
		r,
		models.SourceAffinity,
		func(ctx context.Context) ([]models.Candidate, error) {
			items, err := r.store.AffinityCandidates(
				ctx,
				ids(sig.Categories),
				ids(sig.Channels),
				since,
				limit,
			)

			return candidates(items, models.SourceAffinity), err
		},
	)
}

func (r *Recommender) covisited(
	ctx context.Context,
	seed uuid.UUID,
	limit int,
) ([]models.Candidate, error) {
	return timed(
		ctx,
		r,
		models.SourceCovisitation,
		func(ctx context.Context) ([]models.Candidate, error) {
			list, err := r.store.CovisitedCandidates(ctx, seed, limit)
			normaliseCovisitation(list)

			return list, err
		},
	)
}

// generate runs the surface's sources. Each is bounded by the profile's
// pool size, so the pool is over-generated against any page.
func (r *Recommender) generate(
	ctx context.Context, req Request, sig *models.Signals, pool int, now time.Time,
) ([]models.Candidate, error) {
	since := now.Add(-r.config.Ranking.FreshWindow)
	var lists [][]models.Candidate
	add := func(list []models.Candidate, err error) error {
		lists = append(lists, list)
		return err
	}

	var err error
	switch req.Surface {
	case models.SurfaceHome:
		err = errors.Join(
			add(r.trending(ctx, r.region(req, sig), nil, pool)),
			add(r.fresh(ctx, nil, since, pool)),
		)
		// A cold viewer is ranked on popularity, freshness and region
		// alone: the anonymous ranking.
		if req.Viewer != nil && !sig.Cold() {
			err = errors.Join(err,
				add(r.subscriptions(ctx, *req.Viewer, since, pool)),
				add(r.affinity(ctx, sig, since, pool)),
			)
		}
	case models.SurfaceSubscriptions:
		if req.Viewer != nil {
			err = add(r.subscriptions(ctx, *req.Viewer, time.Time{}, pool))
		}
	case models.SurfaceTrending:
		err = add(r.trending(ctx, r.region(req, sig), req.Category, pool))
	case models.SurfaceRelated:
		var category *uuid.UUID
		if req.Seed != nil {
			seed, serr := r.store.Item(ctx, *req.Seed)
			switch {
			case serr == nil:
				category = seed.CategoryID
			case !errors.Is(serr, models.ErrNotFound):
				return nil, serr
			}
			err = add(r.covisited(ctx, *req.Seed, pool))
		}
		err = errors.Join(err,
			add(r.fresh(ctx, category, since, pool)),
			add(r.trending(ctx, r.region(req, sig), nil, pool)),
		)
	default:
		return nil, fmt.Errorf("%w: unknown surface", models.ErrInvalid)
	}
	if err != nil {
		return nil, err
	}

	merged := Merge(lists...)
	if req.Seed != nil {
		merged = slices.DeleteFunc(
			merged,
			func(c models.Candidate) bool { return c.VideoID == *req.Seed },
		)
	}

	return merged, nil
}

// weights are the profile's, except where a surface defines its own order:
// subscriptions are newest first, and trending keeps its snapshot order.
func weights(surface models.Surface, p *models.Profile) models.Weights {
	switch surface {
	case models.SurfaceSubscriptions:
		return models.Weights{Recency: 1}
	case models.SurfaceRelated:
		return p.Weights
	default:
		w := p.Weights
		// Co-visitation needs a seed, and only related has one.
		w.Covisitation = 0

		return w
	}
}

// Recommend returns one ranked page.
func (r *Recommender) Recommend(ctx context.Context, req Request) (*Page, error) {
	ctx, span := recommendations.Tracer.Start(ctx, "recommendations.Recommend")
	defer span.End()
	started := time.Now()

	cursor, err := r.cursor(req.Cursor)
	if err != nil {
		return nil, err
	}
	now := r.now()
	if cursor != nil {
		now = cursor.At
	}

	profile, err := r.profiles.Active(ctx)
	if err != nil {
		return nil, err
	}
	sig, err := r.signals(ctx, req.Viewer, now)
	if err != nil {
		return nil, err
	}
	cold := sig.Cold()
	r.metrics.ColdStart.Add(ctx, 1, metric.WithAttributes(attribute.Bool("cold", cold),
		attribute.String("surface", surfaceName(req.Surface))))

	cands, err := r.generate(ctx, req, sig, profile.CandidatePoolSize, now)
	if err != nil {
		return nil, err
	}
	r.metrics.CandidatesCount.Record(ctx, int64(len(cands)),
		metric.WithAttributes(attribute.String("surface", surfaceName(req.Surface))))

	ranked := r.rank(req.Surface, cands, sig, profile, now)

	ranked, err = r.filter(ctx, req, ranked, now)
	if err != nil {
		return nil, err
	}

	page := &Page{Cold: cold, Profile: profile.Name}
	limit := r.config.Limit(req.Limit)
	for _, s := range ranked {
		if !cursor.After(s.Score, s.VideoID) {
			continue
		}
		if len(page.Items) == limit {
			last := page.Items[len(page.Items)-1]
			page.NextCursor = Cursor{At: now, Score: last.Score, VideoID: last.VideoID}.Encode()

			break
		}
		page.Items = append(page.Items, RankedItem{
			VideoID: s.VideoID, Score: s.Score, Source: Primary(&s.Candidate),
		})
	}
	r.metrics.RankDuration.Record(ctx, time.Since(started).Seconds(),
		metric.WithAttributes(attribute.String("surface", surfaceName(req.Surface))))

	return page, nil
}

func (r *Recommender) cursor(raw string) (*Cursor, error) {
	if raw == "" {
		return nil, nil
	}

	return DecodeCursor(raw)
}

func (r *Recommender) scorer(now time.Time) Scorer {
	return Scorer{
		RecencyHalfLife:   r.config.Ranking.RecencyHalfLife,
		PopularityCeiling: r.config.Ranking.PopularityCeiling,
		Now:               now,
	}
}

// rank scores the pool for a surface.
func (r *Recommender) rank(
	surface models.Surface,
	cands []models.Candidate,
	sig *models.Signals,
	p *models.Profile,
	now time.Time,
) []Scored {
	if surface != models.SurfaceTrending {
		return Rank(cands, sig, weights(surface, p), r.scorer(now))
	}
	// Trending is precomputed: the snapshot score is the order.
	out := make([]Scored, len(cands))
	for i, c := range cands {
		out[i] = Scored{
			Candidate:  c,
			Components: r.scorer(now).Components(&c, sig),
			Score:      c.TrendingScore,
		}
	}
	byTrendingScore(out)

	return out
}

// filter removes suppressions everywhere and already-watched videos from
// home and related, at the end so it cannot shrink a page silently.
func (r *Recommender) filter(
	ctx context.Context,
	req Request,
	ranked []Scored,
	now time.Time,
) ([]Scored, error) {
	if req.Viewer == nil || len(ranked) == 0 {
		return ranked, nil
	}
	ids := make([]uuid.UUID, len(ranked))
	for i, s := range ranked {
		ids[i] = s.VideoID
	}
	var watchedSince *time.Time
	if req.Surface == models.SurfaceHome || req.Surface == models.SurfaceRelated {
		since := now.Add(-r.config.Signals.ViewRetention)
		watchedSince = &since
	}
	f, err := r.store.Filter(ctx, *req.Viewer, ids, watchedSince)
	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(ranked, func(s Scored) bool { return f.Removes(&s.Item) }), nil
}

// Explanation is why one video scores where it does for one viewer, on the
// home surface.
type Explanation struct {
	VideoID        uuid.UUID
	ViewerID       *uuid.UUID
	Score          float64
	Profile        string
	Sources        []models.Source
	Components     Components
	Weights        models.Weights
	Suppressed     bool
	AlreadyWatched bool
	Cold           bool
}

// Explain scores one video for one viewer as the home surface would, before
// diversity, and says which sources would propose it.
func (r *Recommender) Explain(
	ctx context.Context,
	video uuid.UUID,
	viewer *uuid.UUID,
) (*Explanation, error) {
	now := r.now()
	item, err := r.store.Item(ctx, video)
	if err != nil {
		return nil, err
	}
	profile, err := r.profiles.Active(ctx)
	if err != nil {
		return nil, err
	}
	sig, err := r.signals(ctx, viewer, now)
	if err != nil {
		return nil, err
	}
	req := Request{Surface: models.SurfaceHome, Viewer: viewer}
	pool, err := r.generate(ctx, req, sig, profile.CandidatePoolSize, now)
	if err != nil {
		return nil, err
	}

	cand := models.Candidate{Item: *item}
	if i := slices.IndexFunc(
		pool,
		func(c models.Candidate) bool { return c.VideoID == video },
	); i >= 0 {
		cand = pool[i]
	}
	w := weights(models.SurfaceHome, profile)
	comp := r.scorer(now).Components(&cand, sig)
	ex := &Explanation{
		VideoID: video, ViewerID: viewer, Profile: profile.Name, Sources: cand.Sources,
		Components: comp, Weights: w, Score: comp.Weighted(w), Cold: sig.Cold(),
	}
	if viewer != nil {
		since := now.Add(-r.config.Signals.ViewRetention)
		f, err := r.store.Filter(ctx, *viewer, []uuid.UUID{video}, &since)
		if err != nil {
			return nil, err
		}
		ex.Suppressed = f.SuppressedVideos[video] ||
			(item.ChannelID != nil && f.SuppressedChannels[*item.ChannelID])
		ex.AlreadyWatched = f.Watched[video]
	}

	return ex, nil
}

func surfaceName(s models.Surface) string {
	switch s {
	case models.SurfaceHome:
		return "home"
	case models.SurfaceSubscriptions:
		return "subscriptions"
	case models.SurfaceTrending:
		return "trending"
	case models.SurfaceRelated:
		return "related"
	default:
		return "unspecified"
	}
}
