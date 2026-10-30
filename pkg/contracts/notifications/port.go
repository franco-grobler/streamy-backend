// Package notifications is the published contract of the notifications module:
// the unread badge count, and the event that reports a fan-out's reach.
package notifications

import "context"

// Port is the interface a future consumer would hold for notifications.
// GetUnreadCount is provided and, today, unconsumed; the inbox is the one piece
// of state here another module might reasonably ask about.
type Port interface {
	GetUnreadCount(
		ctx context.Context,
		req *GetUnreadCountRequest,
	) (*GetUnreadCountResponse, error)
}

// Subjects notifications publishes on, each carrying the payload named after
// it.
const (
	// SubjectNotificationSent carries a NotificationsNotificationSent, one per
	// fan-out page rather than per recipient.
	SubjectNotificationSent = "streamy.notifications.notification.sent"
)
