// Package users is the published contract of the users module: channel
// lookups for the modules that display a channel, the preferences other
// modules apply on a viewer's behalf, and the lifecycle events of profiles and
// channels.
//
// users is a source of identity rather than a follower of it. It consumes one
// event, auth's streamy.auth.account.deleted, and calls only auth, so any
// module may depend on it without creating a cycle in the port graph.
package users

import "context"

// Port is the interface other modules hold for users. GetChannels is batched:
// every consumer uses it to hydrate a list, and a per-item call would turn a
// page into one round trip per card in the micro-services build.
// GetViewerPreferences is batched too, for a fan-out over many viewers.
type Port interface {
	GetChannels(ctx context.Context, req *GetChannelsRequest) (*GetChannelsResponse, error)
	GetChannelByHandle(
		ctx context.Context,
		req *GetChannelByHandleRequest,
	) (*GetChannelByHandleResponse, error)
	GetChannelForUser(
		ctx context.Context,
		req *GetChannelForUserRequest,
	) (*GetChannelForUserResponse, error)
	// GetViewerPreferences answers what each viewer asked to be shown. A
	// caller with no answer for a signed-in viewer applies restricted mode.
	GetViewerPreferences(
		ctx context.Context,
		req *GetViewerPreferencesRequest,
	) (*GetViewerPreferencesResponse, error)
}

// Subjects users publishes on, each carrying the payload named after it.
const (
	// SubjectProfileCreated carries a UsersProfileCreated.
	SubjectProfileCreated = "streamy.users.profile.created"
	// SubjectProfileDeleted carries a UsersProfileDeleted.
	SubjectProfileDeleted = "streamy.users.profile.deleted"
	// SubjectChannelCreated carries a UsersChannelCreated.
	SubjectChannelCreated = "streamy.users.channel.created"
	// SubjectChannelUpdated carries a UsersChannelUpdated.
	SubjectChannelUpdated = "streamy.users.channel.updated"
)
