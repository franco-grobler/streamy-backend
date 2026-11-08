// Package feedtest is the feed module's test harness: fakes for every port
// it consumes, counting their calls so tests can hold the module to one
// call per port per page, and a world of videos to hydrate.
package feedtest

import (
	"context"
	"fmt"
	"sync"
	"time"
	"uuid"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// ErrDown is what a failing fake returns: what a resilient adapter returns
// with its breaker open.
var ErrDown = status.Error(codes.Unavailable, "feedtest: provider is down")

// counter counts calls by operation.
type counter struct {
	mu    sync.Mutex
	calls map[string]int
}

func (c *counter) hit(op string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.calls == nil {
		c.calls = map[string]int{}
	}
	c.calls[op]++
}

// Calls reports how often op was called.
func (c *counter) Calls(op string) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.calls[op]
}

// Reset forgets the counts.
func (c *counter) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = nil
}

// wait blocks for d or until ctx ends.
func wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Recommendations fakes the recommendations port: Recommend returns Items
// in order, and the suppression writes are recorded.
type Recommendations struct {
	counter
	mu sync.Mutex

	Items      []*recommendationscontract.RankedItem
	NextCursor string
	Err        error
	WriteErr   error
	Requests   []*recommendationscontract.RecommendRequest
	Suppressed map[string]bool
	CreatedAt  time.Time
}

var _ recommendationscontract.Port = (*Recommendations)(nil)

// Recommend implements the port.
func (r *Recommendations) Recommend(
	_ context.Context, req *recommendationscontract.RecommendRequest,
) (*recommendationscontract.RecommendResponse, error) {
	r.hit("Recommend")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Requests = append(r.Requests, req)
	if r.Err != nil {
		return nil, r.Err
	}

	return &recommendationscontract.RecommendResponse{Items: r.Items, NextCursor: r.NextCursor}, nil
}

// RankSuggestions implements the port; feed never calls it.
func (r *Recommendations) RankSuggestions(
	context.Context, *recommendationscontract.RankSuggestionsRequest,
) (*recommendationscontract.RankSuggestionsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "feed does not rank suggestions")
}

// GetViewerSignals implements the port; feed never calls it.
func (r *Recommendations) GetViewerSignals(
	context.Context, *recommendationscontract.GetViewerSignalsRequest,
) (*recommendationscontract.GetViewerSignalsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "feed does not read signals")
}

func suppressionKey(viewer, video, channel string) string {
	return fmt.Sprintf("%s|%s|%s", viewer, video, channel)
}

// SetSuppression implements the port.
func (r *Recommendations) SetSuppression(
	_ context.Context, req *recommendationscontract.SetSuppressionRequest,
) (*recommendationscontract.SetSuppressionResponse, error) {
	r.hit("SetSuppression")
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.WriteErr != nil {
		return nil, r.WriteErr
	}
	if r.Suppressed == nil {
		r.Suppressed = map[string]bool{}
	}
	r.Suppressed[suppressionKey(req.GetViewerId(), req.GetVideoId(), req.GetChannelId())] = true
	resp := &recommendationscontract.SetSuppressionResponse{}
	if !r.CreatedAt.IsZero() {
		resp.CreatedAt = timestamppb.New(r.CreatedAt)
	}

	return resp, nil
}

// ClearSuppression implements the port.
func (r *Recommendations) ClearSuppression(
	_ context.Context, req *recommendationscontract.ClearSuppressionRequest,
) (*recommendationscontract.ClearSuppressionResponse, error) {
	r.hit("ClearSuppression")
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.WriteErr != nil {
		return nil, r.WriteErr
	}
	delete(r.Suppressed, suppressionKey(req.GetViewerId(), req.GetVideoId(), req.GetChannelId()))

	return &recommendationscontract.ClearSuppressionResponse{}, nil
}

// IsSuppressed reports whether a suppression is recorded.
func (r *Recommendations) IsSuppressed(viewer, video, channel string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.Suppressed[suppressionKey(viewer, video, channel)]
}

// Video fakes the video port.
type Video struct {
	counter
	mu sync.Mutex

	Videos     map[string]*videocontract.Video
	Visible    map[string]bool
	VideosErr  error
	VisibleErr error
	Delay      time.Duration
	// Checked is the last IsVisibleTo request.
	Checked *videocontract.IsVisibleToRequest
}

var _ videocontract.Port = (*Video)(nil)

// GetVideos implements the port.
func (v *Video) GetVideos(
	ctx context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	v.hit("GetVideos")
	if err := wait(ctx, v.Delay); err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.VideosErr != nil {
		return nil, v.VideosErr
	}
	out := map[string]*videocontract.Video{}
	for _, id := range req.GetVideoIds() {
		if x, ok := v.Videos[id]; ok {
			out[id] = x
		}
	}

	return &videocontract.GetVideosResponse{Videos: out}, nil
}

// IsVisibleTo implements the port.
func (v *Video) IsVisibleTo(
	_ context.Context, req *videocontract.IsVisibleToRequest,
) (*videocontract.IsVisibleToResponse, error) {
	v.hit("IsVisibleTo")
	v.mu.Lock()
	defer v.mu.Unlock()
	v.Checked = req
	if v.VisibleErr != nil {
		return nil, v.VisibleErr
	}
	out := map[string]bool{}
	for _, id := range req.GetVideoIds() {
		out[id] = v.Visible[id]
	}

	return &videocontract.IsVisibleToResponse{Visible: out}, nil
}

// Hide makes a video invisible.
func (v *Video) Hide(id string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.Visible[id] = false
}

// Users fakes the users port.
type Users struct {
	// Embedded for the operations this module does not consume, such as
	// GetViewerPreferences: calling one panics.
	userscontract.Port

	counter

	Channels map[string]*userscontract.Channel
	Err      error
	// Asked is the last GetChannels request.
	Asked []string
}

var _ userscontract.Port = (*Users)(nil)

// GetChannels implements the port.
func (u *Users) GetChannels(
	_ context.Context, req *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	u.hit("GetChannels")
	u.Asked = req.GetChannelIds()
	if u.Err != nil {
		return nil, u.Err
	}
	out := map[string]*userscontract.Channel{}
	for _, id := range req.GetChannelIds() {
		if c, ok := u.Channels[id]; ok {
			out[id] = c
		}
	}

	return &userscontract.GetChannelsResponse{Channels: out}, nil
}

// GetChannelByHandle implements the port; feed never calls it.
func (u *Users) GetChannelByHandle(
	context.Context, *userscontract.GetChannelByHandleRequest,
) (*userscontract.GetChannelByHandleResponse, error) {
	return nil, status.Error(codes.Unimplemented, "feed does not look up handles")
}

// GetChannelForUser implements the port; feed never calls it.
func (u *Users) GetChannelForUser(
	context.Context, *userscontract.GetChannelForUserRequest,
) (*userscontract.GetChannelForUserResponse, error) {
	return nil, status.Error(codes.Unimplemented, "feed does not look up owners")
}

// Engagement fakes the engagement port.
type Engagement struct {
	counter

	Stats      map[string]*engagementcontract.VideoStats
	Ratings    map[string]engagementcontract.Rating
	Subscribed map[string]bool
	StatsErr   error
	StateErr   error
	// State is the last GetViewerState request.
	State *engagementcontract.GetViewerStateRequest
}

var _ engagementcontract.Port = (*Engagement)(nil)

// GetVideoStats implements the port.
func (e *Engagement) GetVideoStats(
	_ context.Context, req *engagementcontract.GetVideoStatsRequest,
) (*engagementcontract.GetVideoStatsResponse, error) {
	e.hit("GetVideoStats")
	if e.StatsErr != nil {
		return nil, e.StatsErr
	}
	out := map[string]*engagementcontract.VideoStats{}
	for _, id := range req.GetVideoIds() {
		if s, ok := e.Stats[id]; ok {
			out[id] = s
		}
	}

	return &engagementcontract.GetVideoStatsResponse{Stats: out}, nil
}

// GetViewerState implements the port.
func (e *Engagement) GetViewerState(
	_ context.Context, req *engagementcontract.GetViewerStateRequest,
) (*engagementcontract.GetViewerStateResponse, error) {
	e.hit("GetViewerState")
	e.State = req
	if e.StateErr != nil {
		return nil, e.StateErr
	}

	return &engagementcontract.GetViewerStateResponse{
		Ratings:    e.Ratings,
		Subscribed: e.Subscribed,
	}, nil
}

// GetSubscriberIDs implements the port; feed never calls it.
func (e *Engagement) GetSubscriberIDs(
	context.Context, *engagementcontract.GetSubscriberIDsRequest,
) (*engagementcontract.GetSubscriberIDsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "feed does not fan out")
}

// Comments fakes the comments port.
type Comments struct {
	counter

	Counts map[string]*commentscontract.CommentCounts
	Err    error
}

var _ commentscontract.Port = (*Comments)(nil)

// GetCommentCounts implements the port.
func (c *Comments) GetCommentCounts(
	_ context.Context, req *commentscontract.GetCommentCountsRequest,
) (*commentscontract.GetCommentCountsResponse, error) {
	c.hit("GetCommentCounts")
	if c.Err != nil {
		return nil, c.Err
	}
	out := map[string]*commentscontract.CommentCounts{}
	for _, id := range req.GetVideoIds() {
		if n, ok := c.Counts[id]; ok {
			out[id] = n
		}
	}

	return &commentscontract.GetCommentCountsResponse{Counts: out}, nil
}

// World is a set of public videos, every provider able to hydrate them.
type World struct {
	Recommendations *Recommendations
	Video           *Video
	Users           *Users
	Engagement      *Engagement
	Comments        *Comments

	// VideoIDs are the videos in ranked order; ChannelIDs their channels,
	// three videos to a channel.
	VideoIDs   []uuid.UUID
	ChannelIDs []uuid.UUID
}

// Published is when every video in a world was published.
var Published = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

// NewWorld returns a world of n videos, all ranked, visible and hydrated.
func NewWorld(n int) *World {
	w := &World{
		Recommendations: &Recommendations{},
		Video: &Video{
			Videos:  map[string]*videocontract.Video{},
			Visible: map[string]bool{},
		},
		Users: &Users{Channels: map[string]*userscontract.Channel{}},
		Engagement: &Engagement{
			Stats:      map[string]*engagementcontract.VideoStats{},
			Ratings:    map[string]engagementcontract.Rating{},
			Subscribed: map[string]bool{},
		},
		Comments: &Comments{Counts: map[string]*commentscontract.CommentCounts{}},
	}
	sources := []recommendationscontract.CandidateSource{
		recommendationscontract.CandidateSource_CANDIDATE_SOURCE_TRENDING,
		recommendationscontract.CandidateSource_CANDIDATE_SOURCE_FRESH,
		recommendationscontract.CandidateSource_CANDIDATE_SOURCE_AFFINITY,
		recommendationscontract.CandidateSource_CANDIDATE_SOURCE_COVISITATION,
		recommendationscontract.CandidateSource_CANDIDATE_SOURCE_SUBSCRIPTIONS,
	}
	var channel uuid.UUID
	for i := range n {
		if i%3 == 0 {
			channel = uuid.NewV7()
			w.ChannelIDs = append(w.ChannelIDs, channel)
			w.Users.Channels[channel.String()] = &userscontract.Channel{
				Id: channel.String(), Title: fmt.Sprintf("Channel %d", i/3),
				AvatarUrl: "https://img.test/" + channel.String(),
			}
		}
		id := uuid.NewV7()
		key := id.String()
		w.VideoIDs = append(w.VideoIDs, id)
		w.Video.Visible[key] = true
		w.Video.Videos[key] = &videocontract.Video{
			Id: key, ChannelId: channel.String(), Title: fmt.Sprintf("Video %d", i),
			Description: "about " + key, DurationSeconds: int32(60 + i), //nolint:gosec // Small.
			ThumbnailUrl: "https://img.test/" + key, PublishedAt: timestamppb.New(Published),
			Visibility: videocontract.Visibility_VISIBILITY_PUBLIC,
		}
		w.Engagement.Stats[key] = &engagementcontract.VideoStats{
			Views: int64(100 * i),
			Likes: int64(i),
		}
		w.Comments.Counts[key] = &commentscontract.CommentCounts{Total: int64(i)}
		w.Recommendations.Items = append(
			w.Recommendations.Items,
			&recommendationscontract.RankedItem{
				VideoId: key, Score: float32(n - i), Source: sources[i%len(sources)],
			},
		)
	}

	return w
}

// Reset forgets every call count.
func (w *World) Reset() {
	w.Recommendations.Reset()
	w.Video.Reset()
	w.Users.Reset()
	w.Engagement.Reset()
	w.Comments.Reset()
}
