package models

import (
	"context"
	"uuid"
)

// PlaylistFilter selects a page of playlists.
type PlaylistFilter struct {
	// Owner lists one user's playlists, of every kind and visibility.
	Owner *uuid.UUID
	// Channel lists one channel's public user playlists.
	Channel *uuid.UUID
	// After is the id the previous page ended on.
	After *uuid.UUID
	Limit int
}

// PlaylistService is what the module's handlers depend on. Methods taking a
// caller check ownership themselves, under the row lock the change needs.
type PlaylistService interface {
	// ListPlaylists returns a page, newest first, and whether another follows.
	ListPlaylists(ctx context.Context, filter PlaylistFilter) ([]*Playlist, bool, error)
	CreatePlaylist(ctx context.Context, owner uuid.UUID, in NewPlaylist) (*Playlist, error)
	// FindPlaylist returns a playlist the viewer may see, unhydrated;
	// ErrNotFound otherwise.
	FindPlaylist(ctx context.Context, id uuid.UUID, viewer *uuid.UUID) (*Playlist, error)
	// GetPlaylist is FindPlaylist with the playlist's thumbnail.
	GetPlaylist(ctx context.Context, id uuid.UUID, viewer *uuid.UUID) (*Playlist, error)
	UpdatePlaylist(
		ctx context.Context,
		id, caller uuid.UUID,
		patch PlaylistPatch,
	) (*Playlist, error)
	DeletePlaylist(ctx context.Context, id, caller uuid.UUID) error

	// ListItems returns a page of a playlist the viewer may see, hydrated for
	// that viewer: an item they may not watch is marked unavailable for the
	// owner and left out for anyone else.
	ListItems(
		ctx context.Context,
		p *Playlist,
		viewer *uuid.UUID,
		after *ItemCursor,
		limit int,
	) (*ItemPage, error)
	AddItem(ctx context.Context, id, caller, video uuid.UUID) (*Item, error)
	// MoveItem moves an item to follow another, or to the front when after
	// is nil.
	MoveItem(ctx context.Context, id, caller, item uuid.UUID, after *uuid.UUID) (*Item, error)
	RemoveItem(ctx context.Context, id, caller, item uuid.UUID) error

	// SystemPlaylist returns the owner's playlist of a system kind, creating
	// it on first use.
	SystemPlaylist(ctx context.Context, owner uuid.UUID, kind Kind) (*Playlist, error)
	// SaveForLater adds a video to Watch Later, or returns the item already
	// there.
	SaveForLater(ctx context.Context, owner, video uuid.UUID) (*Item, error)
	// RemoveFromWatchLater removes a video from Watch Later, if it is there.
	RemoveFromWatchLater(ctx context.Context, owner, video uuid.UUID) error
}
