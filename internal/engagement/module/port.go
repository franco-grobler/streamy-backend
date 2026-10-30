package module

import (
	"context"
	"errors"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/engagement"
	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
	"github.com/franco-grobler/streamy-backend/internal/engagement/services"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
)

// PortOptions bound the GetSubscriberIDs walk.
type PortOptions struct {
	// DefaultPage is the page size a zero limit asks for, and MaxPage the
	// largest a caller may.
	DefaultPage int
	MaxPage     int
}

// NewPort returns the published contract over the module's own service.
func NewPort(
	ratings models.Ratings,
	subscriptions models.Subscriptions,
	opts PortOptions,
) engagementcontract.Port {
	if opts.DefaultPage <= 0 {
		opts.DefaultPage = 100
	}
	if opts.MaxPage <= 0 {
		opts.MaxPage = 1000
	}
	opts.DefaultPage = min(opts.DefaultPage, opts.MaxPage)

	return port{ratings: ratings, subscriptions: subscriptions, opts: opts}
}

// port implements the published contract. Failures are gRPC status errors,
// as every port's are, so a caller handles them the same whether the call
// crossed a network or not.
type port struct {
	ratings       models.Ratings
	subscriptions models.Subscriptions
	opts          PortOptions
}

// GetVideoStats hydrates the counters of a set of videos in one call.
func (p port) GetVideoStats(
	ctx context.Context,
	req *engagementcontract.GetVideoStatsRequest,
) (*engagementcontract.GetVideoStatsResponse, error) {
	ctx, span := engagement.Tracer.Start(ctx, "engagement.GetVideoStats",
		trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()

	ids, err := parseIDs("video_ids", req.GetVideoIds())
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.Int("streamy.batch_size", len(ids)))

	stats, err := p.ratings.GetStats(ctx, ids)
	if err != nil {
		return nil, internal(span, err)
	}

	res := &engagementcontract.GetVideoStatsResponse{
		Stats: make(map[string]*engagementcontract.VideoStats, len(stats)),
	}
	for id, st := range stats {
		res.Stats[id.String()] = &engagementcontract.VideoStats{
			Views: st.Views, Likes: st.Likes, Dislikes: st.Dislikes,
		}
	}

	return res, nil
}

// GetViewerState answers what a viewer has rated and subscribed to, for a
// page's videos and channels, in one call.
func (p port) GetViewerState(
	ctx context.Context,
	req *engagementcontract.GetViewerStateRequest,
) (*engagementcontract.GetViewerStateResponse, error) {
	ctx, span := engagement.Tracer.Start(ctx, "engagement.GetViewerState",
		trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()

	viewer, err := uuid.Parse(req.GetViewerId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument,
			"viewer_id must be a UUID; an anonymous caller has no state to ask for")
	}
	videos, err := parseIDs("video_ids", req.GetVideoIds())
	if err != nil {
		return nil, err
	}
	channels, err := parseIDs("channel_ids", req.GetChannelIds())
	if err != nil {
		return nil, err
	}

	ratings, err := p.ratings.GetViewerRatings(ctx, viewer, videos)
	if err != nil {
		return nil, internal(span, err)
	}
	subscribed, err := p.subscriptions.Subscribed(ctx, viewer, channels)
	if err != nil {
		return nil, internal(span, err)
	}

	res := &engagementcontract.GetViewerStateResponse{
		Ratings:    make(map[string]engagementcontract.Rating, len(ratings)),
		Subscribed: make(map[string]bool, len(subscribed)),
	}
	for id, r := range ratings {
		res.Ratings[id.String()] = services.ContractRating(r)
	}
	for id, s := range subscribed {
		res.Subscribed[id.String()] = s
	}

	return res, nil
}

// GetSubscriberIDs returns one page of a channel's subscribers. The cursor
// names the last subscriber returned, so it stays valid across restarts of
// either module and is safe for notifications to persist.
func (p port) GetSubscriberIDs(
	ctx context.Context,
	req *engagementcontract.GetSubscriberIDsRequest,
) (*engagementcontract.GetSubscriberIDsResponse, error) {
	ctx, span := engagement.Tracer.Start(ctx, "engagement.GetSubscriberIDs",
		trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()

	channel, err := uuid.Parse(req.GetChannelId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "channel_id must be a UUID")
	}

	limit := int(req.GetLimit())
	switch {
	case limit < 0:
		return nil, status.Error(codes.InvalidArgument, "limit must not be negative")
	case limit == 0:
		limit = p.opts.DefaultPage
	case limit > p.opts.MaxPage:
		limit = p.opts.MaxPage
	}

	page, err := p.subscriptions.SubscriberIDs(ctx, channel, req.GetCursor(), limit)
	if errors.Is(err, models.ErrInvalidCursor) {
		return nil, status.Error(codes.InvalidArgument, "cursor was not issued by this port")
	}
	if err != nil {
		return nil, internal(span, err)
	}

	res := &engagementcontract.GetSubscriberIDsResponse{
		SubscriberIds: make([]string, len(page.Items)),
		NextCursor:    page.Next,
	}
	for i, id := range page.Items {
		res.SubscriberIds[i] = id.String()
	}
	span.SetAttributes(attribute.Int("streamy.page_size", len(page.Items)))

	return res, nil
}

// parseIDs parses identifiers, collapsing duplicates.
func parseIDs(field string, raw []string) ([]uuid.UUID, error) {
	seen := make(map[uuid.UUID]bool, len(raw))
	ids := make([]uuid.UUID, 0, len(raw))
	for _, r := range raw {
		id, err := uuid.Parse(r)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%s: %q is not a UUID", field, r)
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}

	return ids, nil
}

func internal(span trace.Span, err error) error {
	span.RecordError(err)
	return status.Errorf(codes.Internal, "engagement: %v", err)
}
