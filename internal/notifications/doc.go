// Package notifications tells people that something happened: a channel they
// follow published a video, someone replied to their comment, their upload
// failed to encode. It owns the inbox, bell levels, delivery preferences,
// registered devices and the fan-out that turns one publication into a row
// per subscriber. See docs/design/notifications.md.
//
// The root package holds the module's configuration and telemetry; the
// module itself is assembled in internal/notifications/module.
package notifications
