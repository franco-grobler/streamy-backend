package models

import (
	"time"
	"uuid"
)

// Kind distinguishes user playlists from the system ones.
type Kind string

// The kinds.
const (
	KindUser       Kind = "user"
	KindWatchLater Kind = "watch-later"
	KindLiked      Kind = "liked"
)

// System reports whether the platform, not the user, maintains the playlist.
func (k Kind) System() bool { return k == KindWatchLater || k == KindLiked }

// Title is the fixed title of a system playlist.
func (k Kind) Title() string {
	switch k {
	case KindWatchLater:
		return "Watch later"
	case KindLiked:
		return "Liked videos"
	}

	return ""
}

// Visibility is who may see a playlist.
type Visibility string

// The visibilities.
const (
	VisibilityPublic   Visibility = "public"
	VisibilityUnlisted Visibility = "unlisted"
	VisibilityPrivate  Visibility = "private"
)

// Playlist is an ordered collection of videos.
type Playlist struct {
	ID      uuid.UUID
	OwnerID uuid.UUID
	// ChannelID is the owner's channel, when they had one at the last write.
	ChannelID   *uuid.UUID
	Kind        Kind
	Title       string
	Description string
	Visibility  Visibility
	ItemCount   int64
	CreatedAt   time.Time
	UpdatedAt   time.Time

	// ThumbnailURL is the first available item's thumbnail. Filled by the
	// service from video, not stored.
	ThumbnailURL string
}

// OwnedBy reports whether user owns the playlist.
func (p *Playlist) OwnedBy(user uuid.UUID) bool { return p.OwnerID == user }

// VisibleTo reports whether viewer may see the playlist: its owner always,
// anyone else unless it is private. A nil viewer is anonymous.
func (p *Playlist) VisibleTo(viewer *uuid.UUID) bool {
	if viewer != nil && p.OwnedBy(*viewer) {
		return true
	}

	return p.Visibility != VisibilityPrivate
}

// Item is a video's membership and position in a playlist.
type Item struct {
	ID         uuid.UUID
	PlaylistID uuid.UUID
	VideoID    uuid.UUID
	// Position is the sparse ordering value, in its canonical decimal text.
	Position string
	// Unavailable marks a video that is deleted, or one the viewer may not
	// watch. The item keeps its place.
	Unavailable bool
	AddedAt     time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// ItemCursor is where a page of items resumes: after this position and id.
type ItemCursor struct {
	Position string
	ID       uuid.UUID
}

// ItemPage is one page of a playlist's items, in order.
type ItemPage struct {
	Items []*Item
	// Next resumes after this page; nil on the last one.
	Next *ItemCursor
}

// NewPlaylist is what a user supplies to create a playlist.
type NewPlaylist struct {
	Title       string
	Description string
	// Visibility defaults to private.
	Visibility Visibility
}

// PlaylistPatch is a partial update; nil fields are left alone.
type PlaylistPatch struct {
	Title       *string
	Description *string
	Visibility  *Visibility
}
