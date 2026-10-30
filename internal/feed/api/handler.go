package api

import (
	"context"
	"errors"
	"strings"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"
	"github.com/franco-grobler/go-api-gen/runtime/validate"

	"github.com/franco-grobler/streamy-backend/internal/feed/models"
	"github.com/franco-grobler/streamy-backend/internal/feed/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
)

// Pages is what the handler needs of the builder.
type Pages interface {
	Build(ctx context.Context, r services.Request) (*models.Page, error)
	Suppress(
		ctx context.Context,
		viewer uuid.UUID,
		video, channel *uuid.UUID,
	) (*services.Suppression, error)
	Unsuppress(ctx context.Context, viewer uuid.UUID, video, channel *uuid.UUID) error
}

// Service implements Handler.
type Service struct {
	pages Pages
}

var _ Handler = (*Service)(nil)

// NewService returns the handler.
func NewService(pages Pages) *Service { return &Service{pages: pages} }

// The page sizes the specification defaults to.
const (
	defaultLimit        = 30
	defaultRelatedLimit = 20
)

func viewer(ctx context.Context) *uuid.UUID {
	if c, ok := authn.FromContext(ctx); ok {
		return &c.UserID
	}

	return nil
}

// sources maps the recommendations contract's CandidateSource onto this
// API's enum, which predates the extraction of the ranking: co-visitation
// is what the API calls related, fresh is recent. Affinity has no
// counterpart, so an affinity item carries no source rather than a wrong
// one; "popular" is never emitted.
var sources = map[models.Source]GetHomeFeedResponseItemsItemSource{
	models.SourceSubscriptions: GetHomeFeedResponseItemsItemSourceSubscriptions,
	models.SourceTrending:      GetHomeFeedResponseItemsItemSourceTrending,
	models.SourceCovisitation:  GetHomeFeedResponseItemsItemSourceRelated,
	models.SourceFresh:         GetHomeFeedResponseItemsItemSourceRecent,
}

func some[T any](p *T) optional.Optional[T] {
	if p == nil {
		return optional.Unset[T]()
	}

	return optional.Some(*p)
}

func nonEmpty(s string) optional.Optional[string] {
	if s == "" {
		return optional.Unset[string]()
	}

	return optional.Some(s)
}

func response(p *models.Page) *GetHomeFeedResponse {
	resp := &GetHomeFeedResponse{
		Items:      make([]GetHomeFeedResponseItemsItem, len(p.Cards)),
		NextCursor: nonEmpty(p.NextCursor),
	}
	for i, c := range p.Cards {
		item := GetHomeFeedResponseItemsItem{
			VideoID:          c.VideoID,
			Title:            c.Title,
			Description:      nonEmpty(c.Description),
			ChannelID:        some(c.ChannelID),
			ChannelTitle:     nonEmpty(c.ChannelTitle),
			ChannelAvatarURL: nonEmpty(c.ChannelAvatarURL),
			ThumbnailURL:     nonEmpty(c.ThumbnailURL),
			DurationSeconds:  some(c.DurationSeconds),
			PublishedAt:      some(c.PublishedAt),
			Views:            some(c.Views),
			Likes:            some(c.Likes),
			CommentCount:     some(c.CommentCount),
			ViewerSubscribed: some(c.ViewerSubscribed),
		}
		if c.ViewerRating != "" {
			item.ViewerRating = optional.Some(
				GetHomeFeedResponseItemsItemViewerRating(c.ViewerRating),
			)
		}
		if s, ok := sources[c.Source]; ok {
			item.Source = optional.Some(s)
		}
		resp.Items[i] = item
	}
	if len(p.Degraded) > 0 {
		degraded := make([]GetHomeFeedResponseDegradedItem, len(p.Degraded))
		for i, d := range p.Degraded {
			degraded[i] = GetHomeFeedResponseDegradedItem(d)
		}
		resp.Degraded = optional.Some(degraded)
	}

	return resp
}

// failure maps a builder error onto its status.
func failure(err error, seed uuid.UUID) error {
	switch {
	case errors.Is(err, services.ErrInvalidCursor):
		return apierr.Validation().Field(validate.Query, "cursor").
			Fail("value_error", "the cursor is not one this API issued")
	case errors.Is(err, services.ErrRankingUnavailable):
		return apierr.New(503, "unavailable", "Service Unavailable").
			WithDetail("the ranking is unavailable and no cached page is held; no order is invented").
			WithHeader("Retry-After", "5")
	case errors.Is(err, services.ErrNotFound):
		return apierr.NotFound("video", seed)
	case errors.Is(err, services.ErrInvalidTarget):
		return apierr.BadRequest("name exactly one of videoId and channelId")
	case errors.Is(err, services.ErrSuppressionUnavailable):
		return apierr.New(503, "unavailable", "Service Unavailable").
			WithDetail("the suppression could not be recorded; try again")
	default:
		return err
	}
}

func (s *Service) page(ctx context.Context, r services.Request) (*GetHomeFeedResponse, error) {
	p, err := s.pages.Build(ctx, r)
	if err != nil {
		seed := uuid.Nil()
		if r.Seed != nil {
			seed = *r.Seed
		}

		return nil, failure(err, seed)
	}

	return response(p), nil
}

// GetHomeFeed implements Handler: personalised if authenticated, the cold
// ranking if not.
func (s *Service) GetHomeFeed(
	ctx context.Context,
	req GetHomeFeedRequest,
) (*GetHomeFeedResponse, error) {
	return s.page(ctx, services.Request{
		Surface: models.SurfaceHome,
		Viewer:  viewer(ctx),
		Cursor:  req.Query.Cursor.Or(""),
		Limit:   int(req.Query.Limit.Or(defaultLimit)),
	})
}

// GetSubscriptionFeed implements Handler.
func (s *Service) GetSubscriptionFeed(
	ctx context.Context, req GetSubscriptionFeedRequest,
) (*GetHomeFeedResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	return s.page(ctx, services.Request{
		Surface: models.SurfaceSubscriptions,
		Viewer:  &caller.UserID,
		Cursor:  req.Query.Cursor.Or(""),
		Limit:   int(req.Query.Limit.Or(defaultLimit)),
	})
}

// GetTrendingFeed implements Handler. Without a region, recommendations
// picks the caller's own or the global snapshot.
func (s *Service) GetTrendingFeed(
	ctx context.Context,
	req GetTrendingFeedRequest,
) (*GetHomeFeedResponse, error) {
	r := services.Request{
		Surface: models.SurfaceTrending,
		Viewer:  viewer(ctx),
		Region:  strings.ToUpper(req.Query.Region.Or("")),
		Cursor:  req.Query.Cursor.Or(""),
		Limit:   int(req.Query.Limit.Or(defaultLimit)),
	}
	if c, ok := req.Query.CategoryID.Get(); ok {
		r.Category = &c
	}

	return s.page(ctx, r)
}

// GetRelated implements Handler: videos co-watched with the seed, ranked by
// recommendations. A seed the caller cannot see is a 404.
func (s *Service) GetRelated(
	ctx context.Context,
	req GetRelatedRequest,
) (*GetHomeFeedResponse, error) {
	seed := req.Path.ID

	return s.page(ctx, services.Request{
		Surface: models.SurfaceRelated,
		Viewer:  viewer(ctx),
		Seed:    &seed,
		Cursor:  req.Query.Cursor.Or(""),
		Limit:   int(req.Query.Limit.Or(defaultRelatedLimit)),
	})
}

func target(video, channel optional.Optional[uuid.UUID]) (*uuid.UUID, *uuid.UUID) {
	var v, c *uuid.UUID
	if id, ok := video.Get(); ok {
		v = &id
	}
	if id, ok := channel.Get(); ok {
		c = &id
	}

	return v, c
}

// CreateSuppression implements Handler, through recommendations'
// SetSuppression so the next page reflects it.
func (s *Service) CreateSuppression(
	ctx context.Context, req CreateSuppressionRequest,
) (*CreateSuppressionResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}
	video, channel := target(req.Body.VideoID, req.Body.ChannelID)
	sup, err := s.pages.Suppress(ctx, caller.UserID, video, channel)
	if err != nil {
		return nil, failure(err, uuid.Nil())
	}

	return &CreateSuppressionResponse{
		VideoID:   some(sup.VideoID),
		ChannelID: some(sup.ChannelID),
		CreatedAt: sup.CreatedAt,
	}, nil
}

// DeleteSuppression implements Handler.
func (s *Service) DeleteSuppression(
	ctx context.Context,
	req DeleteSuppressionRequest,
) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}
	video, channel := target(req.Query.VideoID, req.Query.ChannelID)
	if err := s.pages.Unsuppress(ctx, caller.UserID, video, channel); err != nil {
		return struct{}{}, failure(err, uuid.Nil())
	}

	return struct{}{}, nil
}
