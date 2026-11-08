package models

import (
	"context"
	"uuid"
)

// Accounts runs the flows that span users and auth that the API starts.
// Account deletion is not one: it starts in auth, which alone can check the
// password it asks for, and reaches users as streamy.auth.account.deleted.
type Accounts interface {
	// Register creates a credential in auth, then the profile here.
	Register(ctx context.Context, reg Registration) (*Profile, error)
	// Reconnect creates the profile of a credential that already exists,
	// for a caller who proved they hold it by signing in.
	Reconnect(ctx context.Context, userID uuid.UUID, p NewProfile) (*Profile, error)
}

// Profiles reads and writes profiles and their preferences.
type Profiles interface {
	GetProfile(ctx context.Context, id uuid.UUID) (*Profile, error)
	UpdateProfile(ctx context.Context, id uuid.UUID, u ProfileUpdate) (*Profile, error)
	// GetPreferences returns nil, without error, for a profile that has
	// never saved any.
	GetPreferences(ctx context.Context, id uuid.UUID) (*Preferences, error)
	ReplacePreferences(ctx context.Context, id uuid.UUID, p Preferences) (*Preferences, error)
}

// Channels reads and writes channels and their handles.
type Channels interface {
	CreateChannel(ctx context.Context, owner uuid.UUID, c NewChannel) (*Channel, error)
	GetChannel(ctx context.Context, id uuid.UUID) (*Channel, error)
	// GetChannels returns the channels found, keyed by identifier.
	GetChannels(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*Channel, error)
	GetChannelByHandle(ctx context.Context, handle string) (*Channel, error)
	GetChannelForUser(ctx context.Context, userID uuid.UUID) (*Channel, error)
	UpdateChannel(ctx context.Context, id uuid.UUID, u ChannelUpdate) (*Channel, error)
	ReplaceBranding(
		ctx context.Context,
		id uuid.UUID,
		avatarKey, bannerKey string,
	) (*Channel, error)
	// CheckHandle returns nil when the handle may be claimed, and a
	// *HandleUnavailableError when it may not.
	CheckHandle(ctx context.Context, handle string) error
}
