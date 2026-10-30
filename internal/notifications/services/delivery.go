package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/notifications"
	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Push is one notification on its way to one device.
type Push struct {
	Device       models.Device
	Notification models.Notification
}

// Pusher is the push transport. It is a delivery adapter rather than a
// design concern, so the module ships only one that logs.
type Pusher interface {
	Push(ctx context.Context, p Push) error
}

// PushError is a failed push with its cause, for the failures metric.
type PushError struct {
	// Cause is a short label, such as "unavailable" or "unregistered".
	Cause string
	// Permanent failures are not retried. An unregistered token also
	// removes the device.
	Permanent bool
	Err       error
}

func (e *PushError) Error() string {
	return fmt.Sprintf("push %s: %v", e.Cause, e.Err)
}

func (e *PushError) Unwrap() error { return e.Err }

// CauseUnregistered is the cause a pusher reports for a token the provider
// no longer recognises; the device is deregistered.
const CauseUnregistered = "unregistered"

type logPusher struct{ logger *slog.Logger }

func (p logPusher) Push(ctx context.Context, push Push) error {
	p.logger.DebugContext(ctx, "push", "device_id", push.Device.ID,
		"platform", push.Device.Platform, "notification_id", push.Notification.ID,
		"kind", push.Notification.Kind)
	return nil
}

// QuietUntil reports whether t falls in the quiet hours of p and, if so,
// when they end. Quiet hours may run over midnight. Preferences without
// both ends, or with a zone that does not load, are never quiet.
func QuietUntil(p models.Preferences, t time.Time) (time.Time, bool) {
	if p.QuietHoursStart == "" || p.QuietHoursEnd == "" {
		return time.Time{}, false
	}
	loc := time.UTC
	if p.TimeZone != "" {
		l, err := time.LoadLocation(p.TimeZone)
		if err != nil {
			return time.Time{}, false
		}
		loc = l
	}

	start, err1 := time.Parse("15:04", p.QuietHoursStart)
	end, err2 := time.Parse("15:04", p.QuietHoursEnd)
	if err1 != nil || err2 != nil {
		return time.Time{}, false
	}

	local := t.In(loc)
	minute := local.Hour()*60 + local.Minute()
	from, to := start.Hour()*60+start.Minute(), end.Hour()*60+end.Minute()

	var quiet bool
	switch {
	case from == to:
		quiet = false
	case from < to:
		quiet = minute >= from && minute < to
	default:
		quiet = minute >= from || minute < to
	}
	if !quiet {
		return time.Time{}, false
	}

	until := time.Date(
		local.Year(),
		local.Month(),
		local.Day(),
		end.Hour(),
		end.Minute(),
		0,
		0,
		loc,
	)
	if !until.After(local) {
		until = until.AddDate(0, 0, 1)
	}

	return until.UTC(), true
}

// backoff is the delay before a push's next attempt.
func backoff(attempt int) time.Duration {
	return min(time.Duration(1<<min(attempt, 10))*time.Second, 10*time.Minute)
}

type queued struct {
	push     Push
	attempts int
	gone     bool
	prefs    models.Preferences
}

// DeliverPushes sends up to a batch of due pushes and returns how many it
// settled. Attempts are claimed with SKIP LOCKED, so instances share the
// queue. A push whose notification has gone since it was queued is
// dropped; one in its recipient's quiet hours waits for them to end.
func (s *Service) DeliverPushes(ctx context.Context) (int, error) {
	settled := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		now := s.clock()
		rows, err := tx.QueryContext(ctx, `select a.notification_id, a.device_id, a.attempts,
				d.user_id, d.platform, d.token, coalesce(d.name, ''), d.registered_at,
				n.id is null, coalesce(n.kind, ''), n.subject_id, n.video_id, n.channel_id,
				n.comment_id, coalesce(n.body, ''), n.created_at,
				coalesce(p.quiet_hours_start, ''), coalesce(p.quiet_hours_end, ''),
				coalesce(p.time_zone, '')
			from notification.delivery_attempts a
			join notification.devices d on d.id = a.device_id
			left join notification.notifications n
				on n.recipient_id = a.recipient_id and n.id = a.notification_id
			left join notification.preferences p on p.user_id = a.recipient_id
			where a.state = 'queued' and a.next_attempt_at <= $1
			order by a.next_attempt_at limit $2
			for update of a skip locked`, now, s.config.Delivery.Batch)
		if err != nil {
			return wrap("claim pushes", err)
		}

		var batch []queued
		for rows.Next() {
			var (
				q         queued
				kind      string
				platform  string
				subject   *uuid.UUID
				createdAt *time.Time
			)
			n, d := &q.push.Notification, &q.push.Device
			if err := rows.Scan(pg.UUID(&n.ID), pg.UUID(&d.ID), &q.attempts, pg.UUID(&d.UserID),
				&platform, &d.Token, &d.Name, &d.RegisteredAt, &q.gone, &kind,
				pg.NullUUID(&subject), pg.NullUUID(&n.VideoID), pg.NullUUID(&n.ChannelID),
				pg.NullUUID(&n.CommentID), &n.Body, &createdAt, &q.prefs.QuietHoursStart,
				&q.prefs.QuietHoursEnd, &q.prefs.TimeZone); err != nil {
				_ = rows.Close()
				return wrap("claim pushes", err)
			}
			d.Platform, n.Kind, n.RecipientID = models.Platform(
				platform,
			), models.Kind(
				kind,
			), d.UserID
			if subject != nil {
				n.SubjectID = *subject
			}
			if createdAt != nil {
				n.CreatedAt = *createdAt
			}
			batch = append(batch, q)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return wrap("claim pushes", err)
		}

		for _, q := range batch {
			if err := s.deliver(ctx, tx, now, q); err != nil {
				return err
			}
			settled++
		}

		return nil
	})

	return settled, err
}

// deliver attempts one claimed push and records the outcome.
func (s *Service) deliver(ctx context.Context, tx *sql.Tx, now time.Time, q queued) error {
	key := []any{q.push.Notification.ID.String(), q.push.Device.ID.String()}
	update := func(query string, args ...any) error {
		_, err := tx.ExecContext(ctx, query, append(key, args...)...)
		return wrap("record push", err)
	}

	if q.gone {
		return update(`delete from notification.delivery_attempts
			where notification_id = $1 and device_id = $2`)
	}
	if until, quiet := QuietUntil(q.prefs, now); quiet {
		return update(`update notification.delivery_attempts set next_attempt_at = $3,
			updated_at = $4 where notification_id = $1 and device_id = $2`, until, now)
	}

	err := s.pusher.Push(ctx, q.push)
	if err == nil {
		if err := update(`update notification.delivery_attempts set state = 'sent',
			attempts = attempts + 1, updated_at = $3
			where notification_id = $1 and device_id = $2`, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`update notification.devices set last_delivery_at = $2 where id = $1`,
			q.push.Device.ID.String(), now)
		return wrap("record push", err)
	}

	cause, permanent := "error", false
	var pushErr *PushError
	if errors.As(err, &pushErr) {
		cause, permanent = pushErr.Cause, pushErr.Permanent
	}
	notifications.DeliveryFailures.Add(ctx, 1, metric.WithAttributes(
		attribute.String("cause", cause),
		attribute.String("platform", string(q.push.Device.Platform)),
	))

	attempts := q.attempts + 1
	if cause == CauseUnregistered {
		_, err := tx.ExecContext(ctx, `delete from notification.devices where id = $1`,
			q.push.Device.ID.String())
		if err != nil {
			return wrap("deregister a dead device", err)
		}
		permanent = true
	}

	if permanent || attempts >= s.config.Delivery.MaxAttempts {
		return update(`update notification.delivery_attempts set state = 'failed',
			attempts = $3, last_error = $4, updated_at = $5
			where notification_id = $1 and device_id = $2`, attempts, err.Error(), now)
	}

	return update(`update notification.delivery_attempts set attempts = $3, last_error = $4,
		next_attempt_at = $5, updated_at = $6 where notification_id = $1 and device_id = $2`,
		attempts, err.Error(), now.Add(backoff(attempts)), now)
}

// Prune deletes notifications and settled pushes older than the retention
// window, a batch at a time, keeping the badge in step. It returns how many
// notifications it removed.
func (s *Service) Prune(ctx context.Context) (int, error) {
	cutoff := s.clock().Add(-s.config.Inbox.Retention)

	var removed int
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `with doomed as (
				select recipient_id, id from notification.notifications
				where created_at < $1 order by created_at limit $2
				for update skip locked
			), deleted as (
				delete from notification.notifications n using doomed
				where n.recipient_id = doomed.recipient_id and n.id = doomed.id
				returning n.id, n.recipient_id, n.read_at
			), pushes as (
				delete from notification.delivery_attempts a using deleted
				where a.notification_id = deleted.id
			), counted as (`+unreadDeleted+`)
			select count(*) from deleted`, cutoff, s.config.Inbox.PruneBatch).Scan(&removed); err != nil {
			return wrap("prune inbox", err)
		}

		_, err := tx.ExecContext(ctx, `delete from notification.delivery_attempts
			where state <> 'queued' and updated_at < $1`, cutoff)

		return wrap("prune pushes", err)
	})

	return removed, err
}
