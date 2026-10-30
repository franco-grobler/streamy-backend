package module

import (
	"context"
	"errors"
	"strings"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/users"
	"github.com/franco-grobler/streamy-backend/internal/users/api"
	"github.com/franco-grobler/streamy-backend/internal/users/models"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
)

// PublicURLs names the public URL of an object, for the avatar a channel is
// shown with.
type PublicURLs interface {
	PublicURL(key string) string
}

// NewPort returns the published contract over the module's own service.
func NewPort(channels models.Channels, images PublicURLs) userscontract.Port {
	return port{channels: channels, images: images}
}

// port implements the published contract. Failures are gRPC status errors,
// as every port's are, so a caller handles them the same whether the call
// crossed a network or not. A miss is an answer, not an error, so it does
// not count against the caller's circuit breaker.
type port struct {
	channels models.Channels
	images   PublicURLs
}

// GetChannels hydrates a list of channels in one call.
func (p port) GetChannels(
	ctx context.Context,
	req *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	ctx, span := users.Tracer.Start(
		ctx,
		"users.GetChannels",
		trace.WithSpanKind(trace.SpanKindServer),
	)
	defer span.End()

	seen := make(map[uuid.UUID]bool, len(req.GetChannelIds()))
	ids := make([]uuid.UUID, 0, len(req.GetChannelIds()))
	for _, raw := range req.GetChannelIds() {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "channel_ids: %q is not a UUID", raw)
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}

	// The guard on the batching rule: a distribution collapsing towards one
	// means a consumer has started calling per item.
	users.HydrationBatchSize.Record(ctx, int64(len(req.GetChannelIds())))
	span.SetAttributes(attribute.Int("streamy.batch_size", len(req.GetChannelIds())))

	found, err := p.channels.GetChannels(ctx, ids)
	if err != nil {
		return nil, internal(span, err)
	}

	res := &userscontract.GetChannelsResponse{
		Channels: make(map[string]*userscontract.Channel, len(found)),
	}
	for id, c := range found {
		res.Channels[id.String()] = p.channel(c)
	}

	return res, nil
}

// GetChannelByHandle resolves a handle, with or without its leading @.
func (p port) GetChannelByHandle(
	ctx context.Context,
	req *userscontract.GetChannelByHandleRequest,
) (*userscontract.GetChannelByHandleResponse, error) {
	ctx, span := users.Tracer.Start(
		ctx,
		"users.GetChannelByHandle",
		trace.WithSpanKind(trace.SpanKindServer),
	)
	defer span.End()

	if strings.TrimSpace(req.GetHandle()) == "" {
		return nil, status.Error(codes.InvalidArgument, "a handle is required")
	}

	c, err := p.channels.GetChannelByHandle(ctx, req.GetHandle())
	if errors.Is(err, models.ErrNotFound) {
		return &userscontract.GetChannelByHandleResponse{}, nil
	}
	if err != nil {
		return nil, internal(span, err)
	}

	return &userscontract.GetChannelByHandleResponse{Channel: p.channel(c)}, nil
}

// GetChannelForUser finds the channel a user publishes as.
func (p port) GetChannelForUser(
	ctx context.Context,
	req *userscontract.GetChannelForUserRequest,
) (*userscontract.GetChannelForUserResponse, error) {
	ctx, span := users.Tracer.Start(
		ctx,
		"users.GetChannelForUser",
		trace.WithSpanKind(trace.SpanKindServer),
	)
	defer span.End()

	id, err := uuid.Parse(req.GetUserId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "user_id is not a UUID")
	}

	c, err := p.channels.GetChannelForUser(ctx, id)
	if errors.Is(err, models.ErrNotFound) {
		return &userscontract.GetChannelForUserResponse{}, nil
	}
	if err != nil {
		return nil, internal(span, err)
	}

	return &userscontract.GetChannelForUserResponse{Channel: p.channel(c)}, nil
}

func (p port) channel(c *models.Channel) *userscontract.Channel {
	out := &userscontract.Channel{
		Id:        c.ID.String(),
		UserId:    c.OwnerID.String(),
		Handle:    c.Handle,
		Title:     c.Title,
		Keywords:  c.Keywords,
		CreatedAt: timestamppb.New(c.CreatedAt),
	}
	if c.Description != nil {
		out.Description = *c.Description
	}
	if c.Country != nil {
		out.Country = *c.Country
	}
	if c.Avatar != nil {
		out.AvatarUrl = api.ImageURL(p.images, c.Avatar)
	}

	return out
}

func internal(span trace.Span, err error) error {
	span.RecordError(err)
	return status.Errorf(codes.Internal, "users: %v", err)
}
