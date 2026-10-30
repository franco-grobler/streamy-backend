// Package playlists is the published contract of the playlists module:
// playlist summaries for hydration, and the one event search needs to index
// them.
package playlists

import "context"

// Port is the interface feed and search hold for playlists.
type Port interface {
	GetPlaylists(ctx context.Context, req *GetPlaylistsRequest) (*GetPlaylistsResponse, error)
}

// Subjects playlists publishes on, each carrying the payload named after it.
const (
	// SubjectPlaylistChanged carries a PlaylistsPlaylistChanged. Item additions
	// and removals are deliberately not published: nothing downstream reacts to
	// them.
	SubjectPlaylistChanged = "streamy.playlists.playlist.changed"
)
