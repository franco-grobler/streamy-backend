// Package models holds the notifications module's domain types and the
// interface its handlers depend on. The schema is declared in schema.sql.
package models

import (
	"context"
	"errors"
	"time"
	"uuid"
)

// Kind is what a notification is about. The values are the API's.
type Kind string

// The kinds, one per consumed event that produces a notification.
const (
	KindVideoPublished  Kind = "video-published"
	KindCommentReply    Kind = "comment-reply"
	KindCommentOnVideo  Kind = "comment-on-video"
	KindCommentFlagged  Kind = "comment-flagged"
	KindTranscodeFailed Kind = "transcode-failed"
	KindNewSubscriber   Kind = "new-subscriber"
)

// Kinds lists every kind, in declaration order.
var Kinds = []Kind{
	KindVideoPublished, KindCommentReply, KindCommentOnVideo,
	KindCommentFlagged, KindTranscodeFailed, KindNewSubscriber,
}

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool {
	for _, known := range Kinds {
		if k == known {
			return true
		}
	}

	return false
}

// Level is a subscriber's bell level for a channel.
type Level string

// The levels. Personalised is the default.
const (
	LevelAll          Level = "all"
	LevelPersonalised Level = "personalised"
	LevelNone         Level = "none"
)

// DefaultLevel applies when neither a channel level nor a preference is set.
const DefaultLevel = LevelPersonalised

// Valid reports whether l is a known level.
func (l Level) Valid() bool {
	return l == LevelAll || l == LevelPersonalised || l == LevelNone
}

// Notification is one inbox entry.
type Notification struct {
	ID          uuid.UUID
	RecipientID uuid.UUID
	Kind        Kind
	// SubjectID is what the notification is about (the video, comment, job
	// or subscriber, per kind), and is unique with the recipient and kind.
	SubjectID   uuid.UUID
	VideoID     *uuid.UUID
	ChannelID   *uuid.UUID
	CommentID   *uuid.UUID
	Body        string
	FanoutJobID *uuid.UUID
	ReadAt      *time.Time
	CreatedAt   time.Time
}

// Read reports whether the notification has been read.
func (n *Notification) Read() bool { return n.ReadAt != nil }

// InboxFilter narrows an inbox page.
type InboxFilter struct {
	UnreadOnly bool
	// Before is the id the previous page ended on; the inbox is newest
	// first.
	Before *uuid.UUID
	Limit  int
}

// Display is what hydration adds to a notification when the inbox is read:
// the video's title and thumbnail, or the channel's name and avatar.
type Display struct {
	Title        string
	ThumbnailURL string
}

// Preferences are a user's global settings.
type Preferences struct {
	DefaultLevel Level
	// Kinds opts out per kind: a kind mapped to false is not delivered, and
	// one absent is.
	Kinds map[Kind]bool
	Push  bool
	Email bool
	// QuietHoursStart and QuietHoursEnd are local times of day, HH:MM, in
	// TimeZone. Push is held during them; the inbox is not.
	QuietHoursStart string
	QuietHoursEnd   string
	TimeZone        string
}

// DefaultPreferences are what a user who has set nothing gets.
func DefaultPreferences() Preferences {
	return Preferences{DefaultLevel: DefaultLevel, Kinds: map[Kind]bool{}, Push: true}
}

// Wants reports whether the preferences let a kind through.
func (p Preferences) Wants(k Kind) bool {
	on, set := p.Kinds[k]
	return !set || on
}

// Platform is a push platform.
type Platform string

// The push platforms.
const (
	PlatformIOS     Platform = "ios"
	PlatformAndroid Platform = "android"
	PlatformWeb     Platform = "web"
)

// NewDevice is what a client registers.
type NewDevice struct {
	Platform Platform
	Token    string
	Name     string
}

// Device is a registered push endpoint.
type Device struct {
	ID             uuid.UUID
	UserID         uuid.UUID
	Platform       Platform
	Token          string
	Name           string
	RegisteredAt   time.Time
	LastDeliveryAt *time.Time
}

// Subscription is a stored bell level.
type Subscription struct {
	ChannelID uuid.UUID
	Level     Level
}

// Errors the handlers translate into responses.
var (
	// ErrNotFound is a notification, device or channel that does not exist
	// for the caller.
	ErrNotFound = errors.New("notifications: not found")
	// ErrInvalid is input the specification cannot express a rule for, such
	// as an unknown time zone.
	ErrInvalid = errors.New("notifications: invalid")
)

// InvalidError names the field at fault.
type InvalidError struct {
	Field  string
	Reason string
}

func (e *InvalidError) Error() string { return "notifications: " + e.Field + ": " + e.Reason }

// Unwrap makes errors.Is(err, ErrInvalid) hold.
func (e *InvalidError) Unwrap() error { return ErrInvalid }

// InboxService is what the HTTP handlers depend on.
type InboxService interface {
	// ListInbox returns a page, newest first, and whether more follow.
	ListInbox(ctx context.Context, user uuid.UUID, f InboxFilter) ([]Notification, bool, error)
	// Hydrate labels a page with titles and thumbnails. It degrades: what
	// cannot be read is simply absent.
	Hydrate(ctx context.Context, items []Notification) map[uuid.UUID]Display
	UnreadCount(ctx context.Context, user uuid.UUID) (int64, error)
	MarkRead(ctx context.Context, user, id uuid.UUID) (*Notification, error)
	// MarkAllRead returns the unread count afterwards.
	MarkAllRead(ctx context.Context, user uuid.UUID) (int64, error)
	Dismiss(ctx context.Context, user, id uuid.UUID) error

	GetPreferences(ctx context.Context, user uuid.UUID) (Preferences, error)
	ReplacePreferences(ctx context.Context, user uuid.UUID, p Preferences) (Preferences, error)

	RegisterDevice(ctx context.Context, user uuid.UUID, d NewDevice) (*Device, error)
	DeregisterDevice(ctx context.Context, user, id uuid.UUID) error

	// GetLevel reads the level a user set for a channel; ok is false when
	// they set none, and the channel follows their default.
	GetLevel(ctx context.Context, user, channel uuid.UUID) (level Level, ok bool, err error)
	SetLevel(ctx context.Context, user, channel uuid.UUID, level Level) (Subscription, error)
	ResetLevel(ctx context.Context, user, channel uuid.UUID) error
}
