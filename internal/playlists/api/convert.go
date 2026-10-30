package api

import (
	"encoding/base64"
	"regexp"
	"strings"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"
	"github.com/franco-grobler/go-api-gen/runtime/validate"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
)

func toPlaylist(p *models.Playlist) CreatePlaylistResponse {
	out := CreatePlaylistResponse{
		Title:       p.Title,
		Description: optional.Some(p.Description),
		OwnerID:     optional.Some(p.OwnerID),
		Kind:        CreatePlaylistResponseKind(p.Kind),
		Visibility:  CreatePlaylistBodyVisibility(p.Visibility),
		ItemCount:   p.ItemCount,
	}
	out.ID = p.ID
	out.CreatedAt = p.CreatedAt
	out.UpdatedAt = p.UpdatedAt
	if p.ChannelID != nil && p.Visibility == models.VisibilityPublic {
		out.ChannelID = optional.Some(*p.ChannelID)
	}
	if p.ThumbnailURL != "" {
		out.ThumbnailURL = optional.Some(p.ThumbnailURL)
	}

	return out
}

func toItem(it *models.Item) *AddPlaylistItemResponse {
	out := &AddPlaylistItemResponse{
		VideoID:     it.VideoID,
		Position:    it.Position,
		Unavailable: it.Unavailable,
		AddedAt:     optional.Some(it.AddedAt),
	}
	out.ID = it.ID
	out.CreatedAt = it.CreatedAt
	out.UpdatedAt = it.UpdatedAt

	return out
}

func toItemPage(page *models.ItemPage) ListPlaylistItemsResponse {
	out := ListPlaylistItemsResponse{Items: make([]AddPlaylistItemResponse, len(page.Items))}
	for i, it := range page.Items {
		out.Items[i] = *toItem(it)
	}
	if page.Next != nil {
		out.NextCursor = optional.Some(encodeItemCursor(*page.Next))
	}

	return out
}

func badCursor() error {
	return apierr.Validation().Field(validate.Query, "cursor").
		Fail("value_error", "the cursor is not one this API issued")
}

// encodeCursor makes the opaque cursor for the page of playlists after id.
func encodeCursor(id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(id.String()))
}

func decodeCursor(cursor optional.Optional[string]) (*uuid.UUID, error) {
	raw, ok := cursor.Get()
	if !ok {
		return nil, nil
	}

	text, err := base64.RawURLEncoding.DecodeString(raw)
	if err == nil {
		if id, err := uuid.Parse(string(text)); err == nil {
			return &id, nil
		}
	}

	return nil, badCursor()
}

// decimal is a position as the store writes it.
var decimal = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// encodeItemCursor makes the opaque cursor over an item's sort key: its
// position, then its id.
func encodeItemCursor(c models.ItemCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(c.Position + "/" + c.ID.String()))
}

func decodeItemCursor(cursor optional.Optional[string]) (*models.ItemCursor, error) {
	raw, ok := cursor.Get()
	if !ok {
		return nil, nil
	}

	text, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, badCursor()
	}

	position, id, ok := strings.Cut(string(text), "/")
	parsed, err := uuid.Parse(id)
	if !ok || err != nil || !decimal.MatchString(position) {
		return nil, badCursor()
	}

	return &models.ItemCursor{Position: position, ID: parsed}, nil
}
