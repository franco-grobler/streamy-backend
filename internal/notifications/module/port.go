package module

import (
	"context"
	"uuid"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
)

// counter is what the port needs of the service.
type counter interface {
	UnreadCount(ctx context.Context, user uuid.UUID) (int64, error)
}

// port implements the published contract over the module's own service.
// Failures are gRPC status errors, as every port's are.
type port struct {
	service counter
}

var _ notificationscontract.Port = port{}

// GetUnreadCount returns a user's badge count, from the counter. A user with
// no notifications has a count of zero.
func (p port) GetUnreadCount(
	ctx context.Context,
	req *notificationscontract.GetUnreadCountRequest,
) (*notificationscontract.GetUnreadCountResponse, error) {
	user, err := uuid.Parse(req.GetUserId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "user_id is not a UUID")
	}

	n, err := p.service.UnreadCount(ctx, user)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "get unread count: %v", err)
	}

	return &notificationscontract.GetUnreadCountResponse{Count: n}, nil
}
