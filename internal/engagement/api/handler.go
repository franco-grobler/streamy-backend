package api

import (
	"context"
	"errors"
	"net/http"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"

	"github.com/franco-grobler/streamy-backend/internal/engagement"
	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/schemas"
)

var _ Handler = (*Service)(nil)

// Options are the handler's settings.
type Options struct {
	// PublicSubscriberLists lists subscribers on GET
	// /channels/{id}/subscribers as well as counting them.
	PublicSubscriberLists bool
}

// Service implements the generated Handler: the business logic behind each
// operation in cmd/engagement/api.yaml. Requests reach it decoded and
// validated.
type Service struct {
	ratings       models.Ratings
	subscriptions models.Subscriptions
	history       models.History
	video         videocontract.Port
	users         userscontract.Port
	opts          Options
}

// NewService returns the handler.
func NewService(
	ratings models.Ratings,
	subscriptions models.Subscriptions,
	history models.History,
	video videocontract.Port,
	users userscontract.Port,
	opts Options,
) *Service {
	return &Service{
		ratings:       ratings,
		subscriptions: subscriptions,
		history:       history,
		video:         video,
		users:         users,
		opts:          opts,
	}
}

// SetVideoRating implements Handler. A viewer may only rate what they can
// watch, which also refuses a deleted video: video answers that question, and
// an answer it cannot give is not guessed.
func (s *Service) SetVideoRating(
	ctx context.Context,
	req SetVideoRatingRequest,
) (*SetVideoRatingResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	if err := s.requireVisible(ctx, caller.UserID, req.Path.ID); err != nil {
		return nil, err
	}

	r := models.Rating(req.Body.Rating)
	stats, err := s.ratings.SetRating(ctx, caller.UserID, req.Path.ID, r)
	if err != nil {
		return nil, problem(err)
	}

	return videoStats(stats, r), nil
}

// DeleteVideoRating implements Handler. Removing a rating needs the video to
// exist, not to be watchable: a viewer may unlike a video that has since been
// made private.
func (s *Service) DeleteVideoRating(
	ctx context.Context,
	req DeleteVideoRatingRequest,
) (*SetVideoRatingResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	found, err := s.video.GetVideos(ctx, &videocontract.GetVideosRequest{
		VideoIds: []string{req.Path.ID.String()},
	})
	if err != nil {
		engagement.Logger.WarnContext(ctx, "video: GetVideos failed", "error", err)
		return nil, unavailable("the video could not be looked up; try again")
	}
	if _, ok := found.GetVideos()[req.Path.ID.String()]; !ok {
		return nil, apierr.NotFound("video", req.Path.ID)
	}

	stats, err := s.ratings.SetRating(ctx, caller.UserID, req.Path.ID, models.RatingNone)
	if err != nil {
		return nil, problem(err)
	}

	return videoStats(stats, models.RatingNone), nil
}

// GetVideoStats implements Handler.
//
// The counters are this module's own, so a video that cannot be looked up
// still gets them: the lookup only turns a deleted or unknown video into a
// 404, and when video is unavailable the page degrades to serving them
// unchecked rather than failing.
func (s *Service) GetVideoStats(
	ctx context.Context,
	req GetVideoStatsRequest,
) (*SetVideoRatingResponse, error) {
	id := req.Path.ID

	found, err := s.video.GetVideos(ctx, &videocontract.GetVideosRequest{
		VideoIds: []string{id.String()},
	})
	switch {
	case err != nil:
		engagement.Logger.WarnContext(ctx, "video: GetVideos failed; serving stats unchecked",
			"error", err)
	case found.GetVideos()[id.String()] == nil:
		return nil, apierr.NotFound("video", id)
	}

	stats, err := s.ratings.GetStats(ctx, []uuid.UUID{id})
	if err != nil {
		return nil, err
	}

	rating := models.RatingNone
	if caller, ok := authn.FromContext(ctx); ok {
		mine, err := s.ratings.GetViewerRatings(ctx, caller.UserID, []uuid.UUID{id})
		if err != nil {
			return nil, err
		}
		rating = mine[id]
	}

	return videoStats(stats[id], rating), nil
}

// Subscribe implements Handler.
//
// The channel is not looked up: a subscription to a channel that does not
// exist is harmless and removed by the profile.deleted cascade if it ever
// did, and a write that waited on users would fail whenever users did. So
// 404 is never returned.
func (s *Service) Subscribe(ctx context.Context, req SubscribeRequest) (*SubscribeResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	sub, err := s.subscriptions.Subscribe(ctx, caller.UserID, req.Path.ID)
	if err != nil {
		return nil, problem(err)
	}

	return subscription(sub), nil
}

// GetSubscription implements Handler. Like Subscribe it does not look the
// channel up, so a channel that does not exist is answered as one the caller
// does not subscribe to.
func (s *Service) GetSubscription(
	ctx context.Context,
	req GetSubscriptionRequest,
) (*SubscribeResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	sub, err := s.subscriptions.GetSubscription(ctx, caller.UserID, req.Path.ID)
	if err != nil {
		return nil, problem(err)
	}

	return subscription(sub), nil
}

// Unsubscribe implements Handler.
func (s *Service) Unsubscribe(ctx context.Context, req UnsubscribeRequest) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	return struct{}{}, s.subscriptions.Unsubscribe(ctx, caller.UserID, req.Path.ID)
}

// GetSubscribers implements Handler.
func (s *Service) GetSubscribers(
	ctx context.Context,
	req GetSubscribersRequest,
) (*GetSubscribersResponse, error) {
	count, err := s.subscriptions.SubscriberCount(ctx, req.Path.ID)
	if err != nil {
		return nil, err
	}

	res := &GetSubscribersResponse{
		ChannelID: req.Path.ID,
		Count:     count,
		Public:    optional.Some(s.opts.PublicSubscriberLists),
	}
	if !s.opts.PublicSubscriberLists {
		return res, nil
	}

	page, err := s.subscriptions.SubscriberIDs(
		ctx, req.Path.ID, req.Query.Cursor.Or(""), int(req.Query.Limit.Or(100)),
	)
	if err != nil {
		return nil, problem(err)
	}

	res.Items = optional.Some(page.Items)
	res.NextCursor = next(page.Next)

	return res, nil
}

// ListSubscriptions implements Handler.
//
// The page is hydrated with one GetChannels call. A channel users no longer
// has is left out: channels go only with their owner's account, and that
// account's profile.deleted removes the subscription too, so the row is on
// its way out. When users is unavailable the page degrades to the
// subscriptions without their channels.
func (s *Service) ListSubscriptions(
	ctx context.Context,
	req ListSubscriptionsRequest,
) (*ListSubscriptionsResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	page, err := s.subscriptions.ListSubscriptions(
		ctx, caller.UserID, req.Query.Cursor.Or(""), int(req.Query.Limit.Or(30)),
	)
	if err != nil {
		return nil, problem(err)
	}

	ids := make([]string, len(page.Items))
	for i, sub := range page.Items {
		ids[i] = sub.ChannelID.String()
	}
	channels, hydrated := s.channels(ctx, ids)

	res := &ListSubscriptionsResponse{
		Items:      make([]SubscribeResponse, 0, len(page.Items)),
		NextCursor: next(page.Next),
	}
	for i := range page.Items {
		item := subscription(&page.Items[i])
		if hydrated {
			c := channels[item.ChannelID.String()]
			if c == nil {
				continue
			}
			item.Channel = optional.Some(subscribedChannel(c))
		}
		res.Items = append(res.Items, *item)
	}

	return res, nil
}

// subscribedChannel is the part of a channel a subscriptions row shows.
func subscribedChannel(c *userscontract.Channel) SubscribeResponseChannel {
	out := SubscribeResponseChannel{Title: c.GetTitle(), Handle: c.GetHandle()}
	if u := c.GetAvatarUrl(); u != "" {
		out.AvatarURL = optional.Some(u)
	}

	return out
}

// ListHistory implements Handler.
//
// The page is hydrated with one GetVideos call so that a video deleted since
// it was watched does not linger until its video.deleted is consumed. When
// video is unavailable the page degrades to the history as stored.
func (s *Service) ListHistory(
	ctx context.Context,
	req ListHistoryRequest,
) (*ListHistoryResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	page, err := s.history.ListHistory(
		ctx, caller.UserID, req.Query.Cursor.Or(""), int(req.Query.Limit.Or(30)),
	)
	if err != nil {
		return nil, problem(err)
	}

	var found map[string]*videocontract.Video
	if len(page.Items) > 0 {
		ids := make([]string, len(page.Items))
		for i, e := range page.Items {
			ids[i] = e.VideoID.String()
		}

		res, err := s.video.GetVideos(ctx, &videocontract.GetVideosRequest{VideoIds: ids})
		if err != nil {
			engagement.Logger.WarnContext(ctx, "video: GetVideos failed; history unhydrated",
				"error", err)
		} else {
			found = res.GetVideos()
		}
	}

	out := &ListHistoryResponse{
		Items:      make([]ListHistoryResponseItemsItem, 0, len(page.Items)),
		NextCursor: next(page.Next),
	}
	for _, e := range page.Items {
		if found != nil && found[e.VideoID.String()] == nil {
			continue
		}
		out.Items = append(out.Items, ListHistoryResponseItemsItem{
			VideoID:   e.VideoID,
			WatchedAt: e.WatchedAt,
		})
	}

	return out, nil
}

// ClearHistory implements Handler.
func (s *Service) ClearHistory(ctx context.Context, _ ClearHistoryRequest) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	return struct{}{}, s.history.ClearHistory(ctx, caller.UserID)
}

// DeleteHistoryEntry implements Handler.
func (s *Service) DeleteHistoryEntry(
	ctx context.Context,
	req DeleteHistoryEntryRequest,
) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	return struct{}{}, s.history.DeleteHistoryEntry(ctx, caller.UserID, req.Path.VideoID)
}

// SetHistoryPaused implements Handler.
func (s *Service) SetHistoryPaused(
	ctx context.Context,
	req SetHistoryPausedRequest,
) (*SetHistoryPausedBody, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	paused, err := s.history.SetHistoryPaused(ctx, caller.UserID, req.Body.Paused)
	if err != nil {
		return nil, err
	}

	return &SetHistoryPausedBody{Paused: paused}, nil
}

// GetHistoryPaused implements Handler.
func (s *Service) GetHistoryPaused(
	ctx context.Context,
	_ GetHistoryPausedRequest,
) (*SetHistoryPausedBody, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	paused, err := s.history.HistoryPaused(ctx, caller.UserID)
	if err != nil {
		return nil, err
	}

	return &SetHistoryPausedBody{Paused: paused}, nil
}

// requireVisible returns the 404 for a video the viewer cannot watch, and a
// 503 when that cannot be established.
func (s *Service) requireVisible(ctx context.Context, viewer, video uuid.UUID) error {
	res, err := s.video.IsVisibleTo(ctx, &videocontract.IsVisibleToRequest{
		ViewerId: viewer.String(),
		VideoIds: []string{video.String()},
	})
	if err != nil {
		engagement.Logger.WarnContext(ctx, "video: IsVisibleTo failed", "error", err)
		return unavailable("whether the video can be watched could not be established; try again")
	}
	if !res.GetVisible()[video.String()] {
		return apierr.NotFound("video", video)
	}

	return nil
}

func videoStats(st *models.VideoStats, viewer models.Rating) *SetVideoRatingResponse {
	out := &SetVideoRatingResponse{
		VideoID:  st.VideoID,
		Views:    st.Views,
		Likes:    st.Likes,
		Dislikes: st.Dislikes,
	}
	if viewer != models.RatingNone {
		out.ViewerRating = optional.Some(SetVideoRatingBodyRating(viewer))
	}

	return out
}

func subscription(sub *models.Subscription) *SubscribeResponse {
	return &SubscribeResponse{
		Model:        schemas.Model{ID: sub.ID},
		ChannelID:    sub.ChannelID,
		SubscribedAt: sub.CreatedAt,
	}
}

func next(cursor string) optional.Optional[string] {
	if cursor == "" {
		return optional.Unset[string]()
	}

	return optional.Some(cursor)
}

// problem renders the services' expected failures.
func problem(err error) error {
	switch {
	case errors.Is(err, models.ErrInvalidCursor):
		return apierr.Validation().Field("query", "cursor").
			Fail("cursor_invalid", "Input should be a cursor from a previous page")
	case errors.Is(err, models.ErrErased):
		return apierr.Forbidden("this account has been deleted")
	case errors.Is(err, models.ErrNotSubscribed):
		return apierr.New(http.StatusNotFound, apierr.SlugNotFound, "Not found").
			WithDetail("the caller does not subscribe to this channel").
			WithExtra("resource", "subscription")
	default:
		return err
	}
}

func unavailable(detail string) *apierr.Problem {
	return apierr.New(http.StatusServiceUnavailable, "service_unavailable", "Service unavailable").
		WithDetail("%s", detail)
}
