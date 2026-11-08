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
// defaults are the preferences of a viewer who has never saved any.
func NewPort(
	channels models.Channels,
	viewers models.Viewers,
	images PublicURLs,
	defaults models.Preferences,
) userscontract.Port {
	return port{channels: channels, viewers: viewers, images: images, defaults: defaults}
}

// port implements the published contract. Failures are gRPC status errors,
// as every port's are, so a caller handles them the same whether the call
// crossed a network or not. A miss is an answer, not an error, so it does
// not count against the caller's circuit breaker.
type port struct {
	channels models.Channels
	viewers  models.Viewers
	images   PublicURLs
	defaults models.Preferences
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

	ids, err := parseIDs("channel_ids", req.GetChannelIds())
	if err != nil {
		return nil, err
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

// GetViewerPreferences answers what each viewer asked to be shown. A viewer
// who has never saved preferences gets the module's defaults, so a caller
// never needs to know them.
func (p port) GetViewerPreferences(
	ctx context.Context,
	req *userscontract.GetViewerPreferencesRequest,
) (*userscontract.GetViewerPreferencesResponse, error) {
	ctx, span := users.Tracer.Start(
		ctx,
		"users.GetViewerPreferences",
		trace.WithSpanKind(trace.SpanKindServer),
	)
	defer span.End()

	ids, err := parseIDs("viewer_ids", req.GetViewerIds())
	if err != nil {
		return nil, err
	}
	span.SetAttributes(attribute.Int("streamy.batch_size", len(req.GetViewerIds())))

	modes, err := p.viewers.RestrictedModes(ctx, ids, p.defaults.RestrictedMode)
	if err != nil {
		return nil, internal(span, err)
	}

	res := &userscontract.GetViewerPreferencesResponse{
		Preferences: make(map[string]*userscontract.ViewerPreferences, len(modes)),
	}
	for id, restricted := range modes {
		res.Preferences[id.String()] = &userscontract.ViewerPreferences{
			RestrictedMode: restricted,
		}
	}

	return res, nil
}

// parseIDs parses a request's identifiers, collapsing duplicates. A
// malformed one fails the whole request, naming the field it came from.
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
