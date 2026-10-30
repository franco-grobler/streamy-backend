package module

import (
	"context"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/comments"
	"github.com/franco-grobler/streamy-backend/internal/comments/models"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
)

// NewPort returns the published contract over the module's own service.
func NewPort(c models.Comments) commentscontract.Port {
	return port{comments: c}
}

// port implements the published contract. Failures are gRPC status errors,
// as every port's are.
type port struct {
	comments models.Comments
}

// GetCommentCounts hydrates the comment counts of a set of videos in one
// call.
func (p port) GetCommentCounts(
	ctx context.Context,
	req *commentscontract.GetCommentCountsRequest,
) (*commentscontract.GetCommentCountsResponse, error) {
	ctx, span := comments.Tracer.Start(ctx, "comments.GetCommentCounts",
		trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()

	seen := make(map[uuid.UUID]bool, len(req.GetVideoIds()))
	ids := make([]uuid.UUID, 0, len(req.GetVideoIds()))
	for _, raw := range req.GetVideoIds() {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "video_ids: %q is not a UUID", raw)
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	span.SetAttributes(attribute.Int("streamy.batch_size", len(ids)))

	counts, err := p.comments.Counts(ctx, ids)
	if err != nil {
		span.RecordError(err)
		return nil, status.Errorf(codes.Internal, "comments: %v", err)
	}

	res := &commentscontract.GetCommentCountsResponse{
		Counts: make(map[string]*commentscontract.CommentCounts, len(counts)),
	}
	for id, n := range counts {
		res.Counts[id.String()] = &commentscontract.CommentCounts{Total: n}
	}

	return res, nil
}
