package module

import (
	"context"
	"time"
	"uuid"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	analyticscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/analytics"
)

// realtime is what the port needs of the service.
type realtime interface {
	RealtimeViews(ctx context.Context, videos []uuid.UUID) (map[uuid.UUID]int64, error)
	RealtimeWindow() time.Duration
}

// port implements the published contract over the module's own service.
// Failures are gRPC status errors, as every port's are.
type port struct {
	service realtime
	now     func() time.Time
}

var _ analyticscontract.Port = port{}

// GetRealtimeViews counts recent views from the realtime window, in one
// query for the whole batch. Every well-formed id is present, with zero
// when the video has no recent views; a malformed one cannot name a video
// and is left out.
func (p port) GetRealtimeViews(
	ctx context.Context,
	req *analyticscontract.GetRealtimeViewsRequest,
) (*analyticscontract.GetRealtimeViewsResponse, error) {
	seen := map[uuid.UUID]bool{}
	ids := make([]uuid.UUID, 0, len(req.GetVideoIds()))
	for _, raw := range req.GetVideoIds() {
		if id, err := uuid.Parse(raw); err == nil && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}

	counts, err := p.service.RealtimeViews(ctx, ids)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get realtime views: %v", err)
	}

	asOf := timestamppb.New(p.now())
	hours := int32(p.service.RealtimeWindow() / time.Hour)
	res := &analyticscontract.GetRealtimeViewsResponse{
		Views: make(map[string]*analyticscontract.RealtimeViews, len(counts)),
	}
	for id, n := range counts {
		res.Views[id.String()] = &analyticscontract.RealtimeViews{
			Views: n, WindowHours: hours, AsOf: asOf,
		}
	}

	return res, nil
}
