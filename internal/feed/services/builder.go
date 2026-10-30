package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/feed"
	"github.com/franco-grobler/streamy-backend/internal/feed/models"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// The outcomes the handlers map onto statuses.
var (
	// ErrRankingUnavailable is a ranking failure with no cached page to
	// stand in: 503. The module does not invent an order.
	ErrRankingUnavailable = errors.New(
		"feed: the ranking is unavailable and no cached page is held",
	)
	// ErrInvalidCursor is a cursor recommendations did not issue: 422.
	ErrInvalidCursor = errors.New("feed: the cursor is not one this API issued")
	// ErrNotFound is a related-videos seed the caller cannot see: 404.
	ErrNotFound = errors.New("feed: no such video")
	// ErrInvalidTarget is a suppression naming neither or both of a video
	// and a channel: 400.
	ErrInvalidTarget = errors.New("feed: name exactly one of a video and a channel")
	// ErrSuppressionUnavailable is a not-interested write that could not be
	// made: 503. Writes do not degrade.
	ErrSuppressionUnavailable = errors.New("feed: the suppression could not be recorded")
)

// Ports are the providers a page is built from.
type Ports struct {
	Recommendations recommendationscontract.Port
	Video           videocontract.Port
	Users           userscontract.Port
	Engagement      engagementcontract.Port
	Comments        commentscontract.Port
}

// PageCache is what the builder needs of FeedCache.
type PageCache interface {
	Get(ctx context.Context, key string, maxAge time.Duration, now time.Time) (*models.Page, error)
	Put(ctx context.Context, key string, r Request, page *models.Page, now time.Time) error
	// Forget drops a viewer's pages.
	Forget(ctx context.Context, viewer uuid.UUID) error
}

// Forget implements PageCache.
func (c *Cache) Forget(ctx context.Context, viewer uuid.UUID) error {
	return c.InvalidateViewer(ctx, c.db, viewer)
}

// Request is one page of one feed.
type Request struct {
	Surface  models.Surface
	Viewer   *uuid.UUID
	Region   string
	Category *uuid.UUID
	Seed     *uuid.UUID
	Cursor   string
	Limit    int
}

// Builder assembles pages: one ranking call, then one batched call per
// hydration port, in parallel, behind it.
type Builder struct {
	config  feed.Config
	ports   Ports
	cache   PageCache
	metrics *Metrics
	logger  *slog.Logger
	now     func() time.Time
}

// NewBuilder returns the builder.
func NewBuilder(
	config feed.Config, ports Ports, cache PageCache, metrics *Metrics, logger *slog.Logger,
	now func() time.Time,
) *Builder {
	return &Builder{
		config:  config,
		ports:   ports,
		cache:   cache,
		metrics: metrics,
		logger:  logger,
		now:     now,
	}
}

var surfaces = map[models.Surface]recommendationscontract.Surface{
	models.SurfaceHome:          recommendationscontract.Surface_SURFACE_HOME,
	models.SurfaceSubscriptions: recommendationscontract.Surface_SURFACE_SUBSCRIPTIONS,
	models.SurfaceTrending:      recommendationscontract.Surface_SURFACE_TRENDING,
	models.SurfaceRelated:       recommendationscontract.Surface_SURFACE_RELATED,
}

var sources = map[recommendationscontract.CandidateSource]models.Source{
	recommendationscontract.CandidateSource_CANDIDATE_SOURCE_SUBSCRIPTIONS: models.SourceSubscriptions,
	recommendationscontract.CandidateSource_CANDIDATE_SOURCE_TRENDING:      models.SourceTrending,
	recommendationscontract.CandidateSource_CANDIDATE_SOURCE_COVISITATION:  models.SourceCovisitation,
	recommendationscontract.CandidateSource_CANDIDATE_SOURCE_AFFINITY:      models.SourceAffinity,
	recommendationscontract.CandidateSource_CANDIDATE_SOURCE_FRESH:         models.SourceFresh,
}

func feedAttr(r Request) attribute.KeyValue { return attribute.String("feed", string(r.Surface)) }

// Build returns a page. Only a ranking failure without a cached page, a bad
// cursor, or a related seed the caller cannot see fails it; every other
// failure degrades it.
func (b *Builder) Build(ctx context.Context, r Request) (*models.Page, error) {
	ctx, span := feed.Tracer.Start(ctx, "feed.build."+string(r.Surface))
	defer span.End()
	started := time.Now()
	defer func() {
		b.metrics.BuildDuration.Record(
			ctx,
			time.Since(started).Seconds(),
			metric.WithAttributes(feedAttr(r)),
		)
	}()

	key := Key(r)
	if r.Viewer == nil && b.config.Cache.TTL > 0 {
		page := b.cached(ctx, r, key, b.config.Cache.TTL, "fresh")
		if page != nil {
			return b.revalidate(ctx, r, page)
		}
	}

	ranked, err := b.rank(ctx, r)
	if errors.Is(err, ErrInvalidCursor) {
		return nil, err
	}
	if err != nil {
		b.degraded(ctx, r, models.ProviderRecommendations)
		b.logger.Warn(
			"ranking failed; falling back to the cached page",
			"feed",
			r.Surface,
			"error",
			err,
		)
		page := b.cached(ctx, r, key, b.config.Cache.FallbackTTL, "fallback")
		if page == nil {
			return nil, ErrRankingUnavailable
		}
		page.Degrade(models.ProviderRecommendations)

		return b.revalidate(ctx, r, page)
	}

	page, err := b.hydrate(ctx, r, ranked)
	if err != nil {
		return nil, err
	}
	// A degraded page is not worth keeping: the next one may be whole.
	if len(page.Degraded) == 0 {
		if err := b.cache.Put(ctx, key, r, page, b.now()); err != nil {
			b.logger.Warn("could not cache a page", "feed", r.Surface, "error", err)
		}
	}

	return page, nil
}

// cached reads the cache, counting the lookup. A cache that cannot be read
// is a miss.
func (b *Builder) cached(
	ctx context.Context,
	r Request,
	key string,
	maxAge time.Duration,
	use string,
) *models.Page {
	page, err := b.cache.Get(ctx, key, maxAge, b.now())
	if err != nil {
		b.logger.Warn("could not read the page cache", "feed", r.Surface, "error", err)
	}
	b.metrics.CacheHits.Add(ctx, 1, metric.WithAttributes(feedAttr(r),
		attribute.String("use", use), attribute.Bool("hit", page != nil)))

	return page
}

func (b *Builder) degraded(ctx context.Context, r Request, provider models.Provider) {
	b.metrics.Degraded.Add(ctx, 1, metric.WithAttributes(feedAttr(r),
		attribute.String("provider", string(provider))))
	b.metrics.PlatformDegraded.Add(ctx, 1, metric.WithAttributes(
		attribute.String("module", "feed"), attribute.String("provider", string(provider))))
}

// rank is the one serial call on the page.
func (b *Builder) rank(
	ctx context.Context,
	r Request,
) (*recommendationscontract.RecommendResponse, error) {
	ctx, span := feed.Tracer.Start(ctx, "recommendations.Recommend")
	defer span.End()
	req := &recommendationscontract.RecommendRequest{
		Surface: surfaces[r.Surface],
		Region:  r.Region,
		Cursor:  r.Cursor,
		Limit:   int32(r.Limit), //nolint:gosec // Bounded by the API at 50.
	}
	if r.Viewer != nil {
		req.ViewerId = r.Viewer.String()
	}
	if r.Seed != nil {
		req.SeedVideoId = r.Seed.String()
	}
	if r.Category != nil {
		req.CategoryId = r.Category.String()
	}

	started := time.Now()
	resp, err := b.ports.Recommendations.Recommend(ctx, req)
	b.metrics.RankingDuration.Record(
		ctx,
		time.Since(started).Seconds(),
		metric.WithAttributes(feedAttr(r)),
	)
	if status.Code(err) == codes.InvalidArgument && r.Cursor != "" {
		return nil, ErrInvalidCursor
	}

	return resp, err
}

// fanout runs the hydration calls, counting them and their batch sizes.
type fanout struct {
	b       *Builder
	calls   atomic.Int64
	timeout time.Duration
}

// call runs one hydration call under a span, with its own deadline.
func call[T any](
	ctx context.Context,
	f *fanout,
	name string,
	batch int,
	fn func(context.Context) (T, error),
) (T, error) {
	f.calls.Add(1)
	f.b.metrics.BatchSize.Record(
		ctx,
		int64(batch),
		metric.WithAttributes(attribute.String("port", name)),
	)
	ctx, span := feed.Tracer.Start(ctx, name)
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	return fn(ctx)
}

func idStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}

	return out
}

// hydration is what the fan-out brought back. A nil error with a nil map
// means the call was not needed.
type hydration struct {
	visible    map[string]bool
	visibleErr error
	videos     map[string]*videocontract.Video
	videosErr  error
	channels   map[string]*userscontract.Channel
	channelErr error
	stats      map[string]*engagementcontract.VideoStats
	statsErr   error
	state      *engagementcontract.GetViewerStateResponse
	stateErr   error
	counts     map[string]*commentscontract.CommentCounts
	countsErr  error
}

// hydrate fans out behind the ranking: visibility, videos, counters and
// comment counts at once, and channels and the viewer's state as soon as the
// videos name their channels. One call per port, whatever the page size.
func (b *Builder) hydrate(
	ctx context.Context, r Request, ranked *recommendationscontract.RecommendResponse,
) (*models.Page, error) {
	page := &models.Page{NextCursor: ranked.GetNextCursor(), Cards: []models.Card{}}
	ids := make([]uuid.UUID, 0, len(ranked.GetItems()))
	for _, it := range ranked.GetItems() {
		id, err := uuid.Parse(it.GetVideoId())
		if err != nil {
			b.logger.Warn("recommendations returned a malformed id", "id", it.GetVideoId())
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 && r.Seed == nil {
		return page, nil
	}

	started := time.Now()
	f := &fanout{b: b, timeout: b.config.Hydration.Timeout}
	h := b.fetch(ctx, f, ids, r.Viewer, r.Seed)
	b.metrics.HydrationDuration.Record(
		ctx,
		time.Since(started).Seconds(),
		metric.WithAttributes(feedAttr(r)),
	)
	b.metrics.HydrationCalls.Record(ctx, f.calls.Load(), metric.WithAttributes(feedAttr(r)))

	if err := b.seedVisible(ctx, r, h); err != nil {
		return nil, err
	}
	b.assemble(ctx, r, page, ranked, h)

	return page, nil
}

func (b *Builder) fetch(
	ctx context.Context,
	f *fanout,
	ids []uuid.UUID,
	viewer, seed *uuid.UUID,
) *hydration {
	h := &hydration{}
	keys := idStrings(ids)
	viewerID := ""
	if viewer != nil {
		viewerID = viewer.String()
	}
	checked := keys
	if seed != nil {
		checked = append([]string{seed.String()}, keys...)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		resp, err := call(ctx, f, "video.IsVisibleTo", len(checked),
			func(ctx context.Context) (*videocontract.IsVisibleToResponse, error) {
				return b.ports.Video.IsVisibleTo(ctx, &videocontract.IsVisibleToRequest{
					ViewerId: viewerID, VideoIds: checked,
				})
			})
		h.visible, h.visibleErr = resp.GetVisible(), err
	})
	if len(keys) == 0 {
		wg.Wait()
		return h
	}
	wg.Go(func() {
		resp, err := call(ctx, f, "engagement.GetVideoStats", len(keys),
			func(ctx context.Context) (*engagementcontract.GetVideoStatsResponse, error) {
				return b.ports.Engagement.GetVideoStats(
					ctx,
					&engagementcontract.GetVideoStatsRequest{VideoIds: keys},
				)
			})
		h.stats, h.statsErr = resp.GetStats(), err
	})
	wg.Go(func() {
		resp, err := call(ctx, f, "comments.GetCommentCounts", len(keys),
			func(ctx context.Context) (*commentscontract.GetCommentCountsResponse, error) {
				return b.ports.Comments.GetCommentCounts(
					ctx,
					&commentscontract.GetCommentCountsRequest{VideoIds: keys},
				)
			})
		h.counts, h.countsErr = resp.GetCounts(), err
	})
	wg.Go(func() {
		resp, err := call(ctx, f, "video.GetVideos", len(keys),
			func(ctx context.Context) (*videocontract.GetVideosResponse, error) {
				return b.ports.Video.GetVideos(ctx, &videocontract.GetVideosRequest{VideoIds: keys})
			})
		h.videos, h.videosErr = resp.GetVideos(), err

		// The ranking carries no channel ids, so these two wait on the
		// videos: still one call each.
		channels := channelIDs(h.videos)
		var inner sync.WaitGroup
		if len(channels) > 0 {
			inner.Go(func() {
				resp, err := call(ctx, f, "users.GetChannels", len(channels),
					func(ctx context.Context) (*userscontract.GetChannelsResponse, error) {
						return b.ports.Users.GetChannels(
							ctx,
							&userscontract.GetChannelsRequest{ChannelIds: channels},
						)
					})
				h.channels, h.channelErr = resp.GetChannels(), err
			})
		}
		if viewer != nil {
			inner.Go(func() {
				h.state, h.stateErr = call(
					ctx,
					f,
					"engagement.GetViewerState",
					len(keys)+len(channels),
					func(ctx context.Context) (*engagementcontract.GetViewerStateResponse, error) {
						return b.ports.Engagement.GetViewerState(
							ctx,
							&engagementcontract.GetViewerStateRequest{
								ViewerId: viewerID, VideoIds: keys, ChannelIds: channels,
							},
						)
					},
				)
			})
		}
		inner.Wait()
	})
	wg.Wait()

	return h
}

func channelIDs(videos map[string]*videocontract.Video) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range videos {
		if c := v.GetChannelId(); c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}

	return out
}

// seedVisible refuses related videos for a seed the caller cannot see. When
// visibility could not be established every candidate is dropped instead,
// so nothing is shown either way.
func (b *Builder) seedVisible(ctx context.Context, r Request, h *hydration) error {
	if h.visibleErr != nil {
		b.metrics.Degraded.Add(ctx, 1, metric.WithAttributes(feedAttr(r),
			attribute.String("provider", "video.IsVisibleTo")))
		b.logger.Warn("visibility could not be established; every candidate is dropped",
			"feed", r.Surface, "error", h.visibleErr)

		return nil
	}
	if r.Seed != nil && !h.visible[r.Seed.String()] {
		return ErrNotFound
	}

	return nil
}

func ratingName(r engagementcontract.Rating) string {
	switch r {
	case engagementcontract.Rating_RATING_LIKE:
		return "like"
	case engagementcontract.Rating_RATING_DISLIKE:
		return "dislike"
	default:
		return ""
	}
}

func ptr[T any](v T) *T { return &v }

// assemble builds the cards in ranked order, dropping whatever the caller
// may not see and leaving out whatever a failed provider would have filled.
func (b *Builder) assemble(
	ctx context.Context,
	r Request,
	page *models.Page,
	ranked *recommendationscontract.RecommendResponse,
	h *hydration,
) {
	for provider, err := range map[models.Provider]error{
		models.ProviderVideo:      h.videosErr,
		models.ProviderUsers:      h.channelErr,
		models.ProviderEngagement: errors.Join(h.statsErr, h.stateErr),
		models.ProviderComments:   h.countsErr,
	} {
		if err != nil {
			page.Degrade(provider)
			b.degraded(ctx, r, provider)
			b.logger.Warn("hydration failed; the page is served without it",
				"feed", r.Surface, "provider", provider, "error", err)
		}
	}
	sortProviders(page.Degraded)
	if h.visibleErr != nil {
		// The failure mode of guessing is exposing a private video.
		return
	}

	for _, it := range ranked.GetItems() {
		key := it.GetVideoId()
		id, err := uuid.Parse(key)
		if err != nil || !h.visible[key] {
			continue
		}
		card := models.Card{VideoID: id, Source: sources[it.GetSource()]}
		if h.videosErr == nil {
			v, ok := h.videos[key]
			if !ok {
				// Visible a moment ago and gone now: nothing to show.
				continue
			}
			fillVideo(&card, v)
		}
		if ch, ok := h.channels[channelKey(card.ChannelID)]; ok && h.channelErr == nil {
			card.ChannelTitle, card.ChannelAvatarURL = ch.GetTitle(), ch.GetAvatarUrl()
		}
		if h.statsErr == nil {
			s := h.stats[key]
			card.Views, card.Likes = ptr(s.GetViews()), ptr(s.GetLikes())
		}
		if h.countsErr == nil {
			card.CommentCount = ptr(h.counts[key].GetTotal())
		}
		if h.state != nil && h.stateErr == nil {
			card.ViewerRating = ratingName(h.state.GetRatings()[key])
			if card.ChannelID != nil {
				card.ViewerSubscribed = ptr(h.state.GetSubscribed()[card.ChannelID.String()])
			}
		}
		page.Cards = append(page.Cards, card)
	}
}

func channelKey(id *uuid.UUID) string {
	if id == nil {
		return ""
	}

	return id.String()
}

func fillVideo(card *models.Card, v *videocontract.Video) {
	card.Title, card.Description, card.ThumbnailURL = v.GetTitle(), v.GetDescription(), v.GetThumbnailUrl()
	if ch, err := uuid.Parse(v.GetChannelId()); err == nil {
		card.ChannelID = &ch
	}
	if d := v.GetDurationSeconds(); d > 0 {
		card.DurationSeconds = ptr(d)
	}
	if p := v.GetPublishedAt(); p != nil && p.IsValid() {
		card.PublishedAt = ptr(p.AsTime().UTC())
	}
}

// providerOrder keeps the degraded list stable for clients and tests.
var providerOrder = []models.Provider{
	models.ProviderRecommendations, models.ProviderVideo, models.ProviderUsers,
	models.ProviderEngagement, models.ProviderComments,
}

func sortProviders(list []models.Provider) {
	slices.SortFunc(list, func(a, b models.Provider) int {
		return slices.Index(providerOrder, a) - slices.Index(providerOrder, b)
	})
}

// revalidate serves a cached page: its content may be reused, but who may
// see each video is asked again, every time.
func (b *Builder) revalidate(
	ctx context.Context,
	r Request,
	page *models.Page,
) (*models.Page, error) {
	f := &fanout{b: b, timeout: b.config.Hydration.Timeout}
	ids := page.VideoIDs()
	h := b.fetchVisibility(ctx, f, ids, r.Viewer, r.Seed)
	b.metrics.HydrationCalls.Record(ctx, f.calls.Load(), metric.WithAttributes(feedAttr(r)))
	if err := b.seedVisible(ctx, r, h); err != nil {
		return nil, err
	}
	cards := []models.Card{}
	if h.visibleErr == nil {
		for _, c := range page.Cards {
			if h.visible[c.VideoID.String()] {
				cards = append(cards, c)
			}
		}
	}
	page.Cards = cards

	return page, nil
}

func (b *Builder) fetchVisibility(
	ctx context.Context,
	f *fanout,
	ids []uuid.UUID,
	viewer, seed *uuid.UUID,
) *hydration {
	h := &hydration{}
	checked := idStrings(ids)
	if seed != nil {
		checked = append([]string{seed.String()}, checked...)
	}
	req := &videocontract.IsVisibleToRequest{VideoIds: checked}
	if viewer != nil {
		req.ViewerId = viewer.String()
	}
	resp, err := call(ctx, f, "video.IsVisibleTo", len(checked),
		func(ctx context.Context) (*videocontract.IsVisibleToResponse, error) {
			return b.ports.Video.IsVisibleTo(ctx, req)
		})
	h.visible, h.visibleErr = resp.GetVisible(), err

	return h
}

// Suppression is a recorded not-interested signal.
type Suppression struct {
	VideoID   *uuid.UUID
	ChannelID *uuid.UUID
	CreatedAt time.Time
}

func target(video, channel *uuid.UUID) error {
	if (video == nil) == (channel == nil) {
		return ErrInvalidTarget
	}

	return nil
}

func writeError(err error) error {
	if status.Code(err) == codes.InvalidArgument {
		return fmt.Errorf("%w: %w", ErrInvalidTarget, err)
	}

	return fmt.Errorf("%w: %w", ErrSuppressionUnavailable, err)
}

// Suppress records a not-interested signal through recommendations, which
// reads it on the very next ranking, and drops the viewer's cached pages so
// a fallback cannot bring the video back.
func (b *Builder) Suppress(
	ctx context.Context,
	viewer uuid.UUID,
	video, channel *uuid.UUID,
) (*Suppression, error) {
	if err := target(video, channel); err != nil {
		return nil, err
	}
	req := &recommendationscontract.SetSuppressionRequest{ViewerId: viewer.String()}
	if video != nil {
		req.Target = &recommendationscontract.SetSuppressionRequest_VideoId{VideoId: video.String()}
	} else {
		req.Target = &recommendationscontract.SetSuppressionRequest_ChannelId{
			ChannelId: channel.String(),
		}
	}
	resp, err := b.ports.Recommendations.SetSuppression(ctx, req)
	if err != nil {
		return nil, writeError(err)
	}
	b.forget(ctx, viewer)
	created := b.now()
	if ts := resp.GetCreatedAt(); ts != nil {
		created = ts.AsTime()
	}

	return &Suppression{VideoID: video, ChannelID: channel, CreatedAt: created.UTC()}, nil
}

// Unsuppress undoes a suppression; undoing one that does not exist succeeds.
func (b *Builder) Unsuppress(
	ctx context.Context,
	viewer uuid.UUID,
	video, channel *uuid.UUID,
) error {
	if err := target(video, channel); err != nil {
		return err
	}
	req := &recommendationscontract.ClearSuppressionRequest{ViewerId: viewer.String()}
	if video != nil {
		req.Target = &recommendationscontract.ClearSuppressionRequest_VideoId{
			VideoId: video.String(),
		}
	} else {
		req.Target = &recommendationscontract.ClearSuppressionRequest_ChannelId{
			ChannelId: channel.String(),
		}
	}
	if _, err := b.ports.Recommendations.ClearSuppression(ctx, req); err != nil {
		return writeError(err)
	}
	b.forget(ctx, viewer)

	return nil
}

func (b *Builder) forget(ctx context.Context, viewer uuid.UUID) {
	if err := b.cache.Forget(ctx, viewer); err != nil {
		b.logger.Warn("could not drop the viewer's cached pages", "error", err)
	}
}

// Sweep deletes pages past the fallback window.
func Sweep(ctx context.Context, cache *Cache, config feed.Config, now time.Time) (int64, error) {
	return cache.Sweep(ctx, now.Add(-config.Cache.FallbackTTL))
}
