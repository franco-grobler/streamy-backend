package api

import (
	"context"
	"errors"
	"net/http"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
)

var _ Handler = (*Service)(nil)

// Service implements the generated Handler over the module's service.
// Requests reach it decoded and validated against cmd/playlists/api.yaml.
type Service struct {
	playlists models.PlaylistService
}

// NewService returns the handler.
func NewService(playlists models.PlaylistService) *Service {
	return &Service{playlists: playlists}
}

// problem turns a domain error into the response the specification
// documents. Anything unrecognised is returned as it is, and becomes a 500
// with its detail withheld.
func problem(err error, resource string, id any) error {
	var conflict *models.ConflictError

	switch {
	case errors.Is(err, models.ErrNoVideo):
		return apierr.NotFound("", nil).WithDetail("no such video, or the caller cannot watch it")
	case errors.Is(err, models.ErrNotFound):
		return apierr.NotFound(resource, id)
	case errors.Is(err, models.ErrForbidden):
		return apierr.Forbidden("the caller does not own this playlist")
	case errors.Is(err, models.ErrUnavailable):
		return apierr.New(http.StatusServiceUnavailable, "unavailable", "Service unavailable").
			WithDetail("a module this request depends on could not be reached")
	case errors.As(err, &conflict):
		return apierr.Conflict("%s", conflict.Reason)
	}

	return err
}

// viewer is the signed-in caller, or nil for an anonymous one.
func viewer(ctx context.Context) *uuid.UUID {
	if c, ok := authn.FromContext(ctx); ok {
		return &c.UserID
	}

	return nil
}

func limit(l optional.Optional[int32]) int {
	return int(l.Or(0))
}

// ListPlaylists implements Handler: a channel's public playlists when one is
// named, and otherwise the caller's own, which needs a caller.
func (s *Service) ListPlaylists(
	ctx context.Context,
	req ListPlaylistsRequest,
) (*ListPlaylistsResponse, error) {
	after, err := decodeCursor(req.Query.Cursor)
	if err != nil {
		return nil, err
	}

	filter := models.PlaylistFilter{
		Channel: req.Query.ChannelID.Ptr(),
		After:   after,
		Limit:   limit(req.Query.Limit),
	}
	if filter.Channel == nil {
		caller, err := authn.Require(ctx)
		if err != nil {
			return nil, err
		}
		filter.Owner = &caller.UserID
	}

	list, more, err := s.playlists.ListPlaylists(ctx, filter)
	if err != nil {
		return nil, err
	}

	out := &ListPlaylistsResponse{Items: make([]CreatePlaylistResponse, len(list))}
	for i, p := range list {
		out.Items[i] = toPlaylist(p)
	}
	if more {
		out.NextCursor = optional.Some(encodeCursor(list[len(list)-1].ID))
	}

	return out, nil
}

// CreatePlaylist implements Handler.
func (s *Service) CreatePlaylist(
	ctx context.Context,
	req CreatePlaylistRequest,
) (*CreatePlaylistResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	p, err := s.playlists.CreatePlaylist(ctx, caller.UserID, models.NewPlaylist{
		Title:       req.Body.Title,
		Description: req.Body.Description.Or(""),
		Visibility:  models.Visibility(req.Body.Visibility.Or("")),
	})
	if err != nil {
		return nil, err
	}

	out := toPlaylist(p)

	return &out, nil
}

// withItems is a playlist and the first page of its items, as the viewer sees
// them.
func (s *Service) withItems(
	ctx context.Context,
	p *models.Playlist,
	cursor optional.Optional[string],
	size optional.Optional[int32],
) (CreatePlaylistResponse, ListPlaylistItemsResponse, error) {
	after, err := decodeItemCursor(cursor)
	if err != nil {
		return CreatePlaylistResponse{}, ListPlaylistItemsResponse{}, err
	}

	page, err := s.playlists.ListItems(ctx, p, viewer(ctx), after, limit(size))
	if err != nil {
		return CreatePlaylistResponse{}, ListPlaylistItemsResponse{}, err
	}

	return toPlaylist(p), toItemPage(page), nil
}

// GetPlaylist implements Handler. A private playlist is absent to everyone
// but its owner.
func (s *Service) GetPlaylist(
	ctx context.Context,
	req GetPlaylistRequest,
) (*GetPlaylistResponse, error) {
	p, err := s.playlists.GetPlaylist(ctx, req.Path.ID, viewer(ctx))
	if err != nil {
		return nil, problem(err, "playlist", req.Path.ID)
	}

	playlist, items, err := s.withItems(ctx, p, optional.Unset[string](), optional.Unset[int32]())
	if err != nil {
		return nil, err
	}

	return &GetPlaylistResponse{Playlist: playlist, Items: items}, nil
}

// UpdatePlaylist implements Handler.
func (s *Service) UpdatePlaylist(
	ctx context.Context,
	req UpdatePlaylistRequest,
) (*CreatePlaylistResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	patch := models.PlaylistPatch{
		Title:       req.Body.Title.Ptr(),
		Description: req.Body.Description.Ptr(),
	}
	if v, ok := req.Body.Visibility.Get(); ok {
		visibility := models.Visibility(v)
		patch.Visibility = &visibility
	}

	p, err := s.playlists.UpdatePlaylist(ctx, req.Path.ID, caller.UserID, patch)
	if err != nil {
		return nil, problem(err, "playlist", req.Path.ID)
	}

	out := toPlaylist(p)

	return &out, nil
}

// DeletePlaylist implements Handler.
func (s *Service) DeletePlaylist(ctx context.Context, req DeletePlaylistRequest) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	if err := s.playlists.DeletePlaylist(ctx, req.Path.ID, caller.UserID); err != nil {
		return struct{}{}, problem(err, "playlist", req.Path.ID)
	}

	return struct{}{}, nil
}

// ListPlaylistItems implements Handler.
func (s *Service) ListPlaylistItems(
	ctx context.Context,
	req ListPlaylistItemsRequest,
) (*ListPlaylistItemsResponse, error) {
	p, err := s.playlists.FindPlaylist(ctx, req.Path.ID, viewer(ctx))
	if err != nil {
		return nil, problem(err, "playlist", req.Path.ID)
	}

	_, items, err := s.withItems(ctx, p, req.Query.Cursor, req.Query.Limit)
	if err != nil {
		return nil, err
	}

	return &items, nil
}

// AddPlaylistItem implements Handler.
func (s *Service) AddPlaylistItem(
	ctx context.Context,
	req AddPlaylistItemRequest,
) (*AddPlaylistItemResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	it, err := s.playlists.AddItem(ctx, req.Path.ID, caller.UserID, req.Body.VideoID)
	if err != nil {
		return nil, problem(err, "playlist", req.Path.ID)
	}

	return toItem(it), nil
}

// MovePlaylistItem implements Handler.
func (s *Service) MovePlaylistItem(
	ctx context.Context,
	req MovePlaylistItemRequest,
) (*AddPlaylistItemResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	it, err := s.playlists.MoveItem(ctx, req.Path.ID, caller.UserID, req.Path.ItemID,
		req.Body.AfterItemID.Ptr())
	if err != nil {
		return nil, problem(err, "playlist item", req.Path.ItemID)
	}

	return toItem(it), nil
}

// DeletePlaylistItem implements Handler.
func (s *Service) DeletePlaylistItem(
	ctx context.Context,
	req DeletePlaylistItemRequest,
) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	err = s.playlists.RemoveItem(ctx, req.Path.ID, caller.UserID, req.Path.ItemID)
	if err != nil {
		return struct{}{}, problem(err, "playlist item", req.Path.ItemID)
	}

	return struct{}{}, nil
}

// system is a system playlist of the caller's and a page of its items.
func (s *Service) system(
	ctx context.Context,
	kind models.Kind,
	cursor optional.Optional[string],
	size optional.Optional[int32],
) (CreatePlaylistResponse, ListPlaylistItemsResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return CreatePlaylistResponse{}, ListPlaylistItemsResponse{}, err
	}

	p, err := s.playlists.SystemPlaylist(ctx, caller.UserID, kind)
	if err != nil {
		return CreatePlaylistResponse{}, ListPlaylistItemsResponse{}, err
	}

	return s.withItems(ctx, p, cursor, size)
}

// GetWatchLater implements Handler.
func (s *Service) GetWatchLater(
	ctx context.Context,
	req GetWatchLaterRequest,
) (*GetWatchLaterResponse, error) {
	playlist, items, err := s.system(ctx, models.KindWatchLater, req.Query.Cursor, req.Query.Limit)
	if err != nil {
		return nil, err
	}

	return &GetWatchLaterResponse{Playlist: playlist, Items: items}, nil
}

// AddToWatchLater implements Handler.
func (s *Service) AddToWatchLater(
	ctx context.Context,
	req AddToWatchLaterRequest,
) (*AddPlaylistItemResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	it, err := s.playlists.SaveForLater(ctx, caller.UserID, req.Path.VideoID)
	if err != nil {
		return nil, problem(err, "video", req.Path.VideoID)
	}

	return toItem(it), nil
}

// RemoveFromWatchLater implements Handler.
func (s *Service) RemoveFromWatchLater(
	ctx context.Context,
	req RemoveFromWatchLaterRequest,
) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	return struct{}{}, s.playlists.RemoveFromWatchLater(ctx, caller.UserID, req.Path.VideoID)
}

// GetLikedVideos implements Handler.
func (s *Service) GetLikedVideos(
	ctx context.Context,
	req GetLikedVideosRequest,
) (*GetLikedVideosResponse, error) {
	playlist, items, err := s.system(ctx, models.KindLiked, req.Query.Cursor, req.Query.Limit)
	if err != nil {
		return nil, err
	}

	return &GetLikedVideosResponse{Playlist: playlist, Items: items}, nil
}
