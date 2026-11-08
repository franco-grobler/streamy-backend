package models

import (
	"errors"
	"time"
	"uuid"
)

// Profile is a person: who someone is, as opposed to how they prove it.
type Profile struct {
	// ID is the public UUID of the profile's credential in auth.
	ID          uuid.UUID
	DisplayName string
	Description *string
	// Country is an ISO 3166-1 alpha-2 code.
	Country *string
	// Avatar is the avatar of the profile's channel, if it has one: a
	// profile is shown with the face its channel publishes under.
	Avatar    *Image
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Image is a branding image in object storage.
type Image struct {
	Key string
	// Version is when the channel's branding was last replaced. Keys are
	// derived from the channel and never change, so this is what makes a new
	// image a new URL. The avatar and banner share it, so replacing one
	// gives the other a new URL too, for the same image.
	Version time.Time
}

// ChannelLink is an external link shown on a channel's about page.
type ChannelLink struct {
	Title string
	URL   string
}

// Channel is a publishing identity.
type Channel struct {
	ID uuid.UUID
	// OwnerID is the public UUID of the owning user.
	OwnerID uuid.UUID
	// Handle is the claimed handle in its original case, with its leading @.
	Handle      string
	Title       string
	Description *string
	// Country is the owner's, which is where a channel's country comes from.
	Country   *string
	Keywords  []string
	Links     []ChannelLink
	Avatar    *Image
	Banner    *Image
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Preferences are a viewer's settings, replaced whole.
type Preferences struct {
	Language            string
	Region              string
	RestrictedMode      bool
	Autoplay            bool
	DefaultQuality      *string
	DefaultPlaybackRate *float32
}

// NewProfile is the profile half of a registration.
type NewProfile struct {
	DisplayName string
	Country     *string
}

// Registration is a new account: the credential for auth and the profile
// kept here.
type Registration struct {
	Username string
	Password string
	NewProfile
}

// Field is a change to one optional field: absent leaves it alone, Clear
// removes it, and otherwise Value replaces it.
type Field[T any] struct {
	Set   bool
	Clear bool
	Value T
}

// Set returns a Field that replaces the value.
func Set[T any](v T) Field[T] { return Field[T]{Set: true, Value: v} }

// Cleared returns a Field that removes the value.
func Cleared[T any]() Field[T] { return Field[T]{Set: true, Clear: true} }

// ProfileUpdate is a partial update of a profile.
type ProfileUpdate struct {
	DisplayName *string
	Description Field[string]
	Country     Field[string]
}

// NewChannel is a channel being created.
type NewChannel struct {
	Handle      string
	Title       string
	Description *string
}

// ChannelUpdate is a partial update of a channel.
type ChannelUpdate struct {
	Title       *string
	Description Field[string]
	Keywords    *[]string
	Links       *[]ChannelLink
}

// HandleReason is why a handle cannot be claimed.
type HandleReason string

// The reasons a handle can be unavailable, as the API names them.
const (
	HandleTaken            HandleReason = "taken"
	HandleReserved         HandleReason = "reserved"
	HandleRecentlyReleased HandleReason = "recently-released"
	HandleInvalid          HandleReason = "invalid"
)

// HandleUnavailableError is returned when a handle cannot be claimed.
type HandleUnavailableError struct {
	Handle string
	Reason HandleReason
}

func (e *HandleUnavailableError) Error() string {
	return "handle " + e.Handle + " is unavailable: " + string(e.Reason)
}

// Errors the services return for expected failures.
var (
	// ErrNotFound is a missing profile or channel.
	ErrNotFound = errors.New("users: not found")
	// ErrProfileExists is a second profile for one credential.
	ErrProfileExists = errors.New("users: the profile already exists")
	// ErrChannelExists is a second channel for one profile.
	ErrChannelExists = errors.New("users: the user already has a channel")
	// ErrUsernameTaken is auth refusing a username that is in use.
	ErrUsernameTaken = errors.New("users: the username is taken")
	// ErrAccountErased is a reconnection to an account that was deleted.
	ErrAccountErased = errors.New("users: the account was deleted")
	// ErrCredentialUnavailable is auth failing to create a credential, so
	// nothing was written.
	ErrCredentialUnavailable = errors.New("users: the credential could not be created")
	// ErrRegistrationCompensated is a profile write that failed after the
	// credential was created, and was rolled back by deleting it.
	ErrRegistrationCompensated = errors.New("users: registration failed and was rolled back")
	// ErrRegistrationIncomplete is a profile write that failed and whose
	// compensation failed too, leaving a credential with no profile.
	ErrRegistrationIncomplete = errors.New(
		"users: registration failed and left a credential behind",
	)
)
