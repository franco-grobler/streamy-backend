package services

import (
	"context"
	"database/sql"
	"uuid"

	"github.com/lib/pq"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/notifications"
	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// writeNotifications is the one statement that writes to the inbox, whether
// for a single comment or a page of a thousand subscribers. It inserts the
// rows, skipping any that already exist on recipient, kind and subject,
// raises each recipient's unread count by what was actually written, and
// queues a push per device of each recipient who allows push — all in one
// round trip, inside tx. Rows are written in recipient order so that two
// concurrent batches lock the same counters in the same order.
//
// It returns how many rows were written per kind.
const writeNotifications = `
with input as (
	select * from unnest(
		$1::uuid[], $2::uuid[], $3::text[], $4::uuid[], $5::uuid[],
		$6::uuid[], $7::uuid[], $8::text[], $9::uuid[]
	) as x (id, recipient_id, kind, subject_id, video_id, channel_id, comment_id, body, job_id)
), ins as (
	insert into notification.notifications (
		id, recipient_id, kind, subject_id, video_id, channel_id, comment_id, body,
		fanout_job_id, created_at
	)
	select id, recipient_id, kind, subject_id, video_id, channel_id, comment_id,
		nullif(body, ''), job_id, $10
	from input order by recipient_id
	on conflict (recipient_id, kind, subject_id) do nothing
	returning id, recipient_id, kind
), counted as (
	insert into notification.unread_counts (user_id, count)
	select recipient_id, count(*) from ins group by recipient_id order by recipient_id
	on conflict (user_id) do update
	set count = notification.unread_counts.count + excluded.count
), queued as (
	insert into notification.delivery_attempts (
		notification_id, device_id, recipient_id, next_attempt_at, created_at, updated_at
	)
	select ins.id, d.id, ins.recipient_id, $10, $10, $10
	from ins
	join notification.devices d on d.user_id = ins.recipient_id
	left join notification.preferences p on p.user_id = ins.recipient_id
	where coalesce(p.push, true)
	on conflict do nothing
)
select kind, count(*) from ins group by kind`

// draft is a notification about to be written.
type draft struct {
	recipient uuid.UUID
	kind      models.Kind
	subject   uuid.UUID
	video     *uuid.UUID
	channel   *uuid.UUID
	comment   *uuid.UUID
	body      string
	job       *uuid.UUID
}

// write inserts drafts in one batch and returns how many of each kind were
// new. The written metric is recorded here, so every path counts the same.
func (s *Service) write(
	ctx context.Context,
	tx *sql.Tx,
	drafts []draft,
) (map[models.Kind]int, error) {
	written := map[models.Kind]int{}
	if len(drafts) == 0 {
		return written, nil
	}

	n := len(drafts)
	ids := make([]uuid.UUID, n)
	recipients := make([]uuid.UUID, n)
	kinds := make(pq.StringArray, n)
	subjects := make([]uuid.UUID, n)
	videos := make(nullUUIDs, n)
	channels := make(nullUUIDs, n)
	comments := make(nullUUIDs, n)
	bodies := make(pq.StringArray, n)
	jobs := make(nullUUIDs, n)
	for i, d := range drafts {
		ids[i] = uuid.NewV7()
		recipients[i] = d.recipient
		kinds[i] = string(d.kind)
		subjects[i] = d.subject
		videos[i], channels[i], comments[i], jobs[i] = d.video, d.channel, d.comment, d.job
		bodies[i] = d.body
	}

	rows, err := tx.QueryContext(ctx, writeNotifications,
		pg.UUIDs(ids), pg.UUIDs(recipients), kinds, pg.UUIDs(subjects),
		videos, channels, comments, bodies, jobs, s.clock())
	if err != nil {
		return nil, wrap("write notifications", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			kind  string
			count int
		)
		if err := rows.Scan(&kind, &count); err != nil {
			return nil, wrap("write notifications", err)
		}
		written[models.Kind(kind)] = count
		notifications.Written.Add(ctx, int64(count),
			metric.WithAttributes(attribute.String("kind", kind)))
	}

	return written, wrap("write notifications", rows.Err())
}

// filtered records suppressed notifications.
func filtered(ctx context.Context, kind models.Kind, reason string, n int) {
	if n == 0 {
		return
	}
	notifications.Filtered.Add(ctx, int64(n), metric.WithAttributes(
		attribute.String("kind", string(kind)),
		attribute.String("reason", reason),
	))
}

// contractKinds maps a kind onto the published enum.
var contractKinds = map[models.Kind]notificationscontract.Kind{
	models.KindVideoPublished:  notificationscontract.Kind_KIND_VIDEO_PUBLISHED,
	models.KindCommentReply:    notificationscontract.Kind_KIND_COMMENT_REPLY,
	models.KindCommentOnVideo:  notificationscontract.Kind_KIND_COMMENT_ON_VIDEO,
	models.KindCommentFlagged:  notificationscontract.Kind_KIND_COMMENT_FLAGGED,
	models.KindTranscodeFailed: notificationscontract.Kind_KIND_TRANSCODE_FAILED,
	models.KindNewSubscriber:   notificationscontract.Kind_KIND_NEW_SUBSCRIBER,
}

// sent describes one notification.sent message.
type sent struct {
	kind    models.Kind
	subject uuid.UUID
	channel *uuid.UUID
	job     *uuid.UUID
	count   int
}

// enqueueSent publishes one notification.sent for a batch, in tx. A batch
// that wrote nothing publishes nothing.
func (s *Service) enqueueSent(ctx context.Context, tx *sql.Tx, b sent) error {
	if b.count == 0 {
		return nil
	}

	msg := &notificationscontract.NotificationsNotificationSent{
		Kind:           contractKinds[b.kind],
		SubjectId:      b.subject.String(),
		RecipientCount: int32(min(b.count, 1<<31-1)),
		OccurredAt:     timestamppb.New(s.clock()),
	}
	if b.channel != nil {
		msg.ChannelId = b.channel.String()
	}
	if b.job != nil {
		msg.FanoutJobId = b.job.String()
	}

	return s.outbox.Enqueue(ctx, tx, notificationscontract.SubjectNotificationSent, msg)
}

// preferencesOf reads the preferences of a set of users. Users who have set
// none are absent.
func preferencesOf(
	ctx context.Context,
	q pg.Querier,
	users []uuid.UUID,
) (map[uuid.UUID]models.Preferences, error) {
	rows, err := q.QueryContext(ctx, `select `+preferenceColumns+`
		from notification.preferences where user_id = any($1::uuid[])`, pg.UUIDs(users))
	if err != nil {
		return nil, wrap("read preferences", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[uuid.UUID]models.Preferences, len(users))
	for rows.Next() {
		id, p, err := scanPreferences(rows)
		if err != nil {
			return nil, err
		}
		out[id] = p
	}

	return out, wrap("read preferences", rows.Err())
}

// notify writes single notifications produced by one event, after dropping
// those the recipient's preferences opt out of, and publishes one
// notification.sent per kind written.
func (s *Service) notify(ctx context.Context, tx *sql.Tx, drafts []draft) error {
	if len(drafts) == 0 {
		return nil
	}

	recipients := make([]uuid.UUID, len(drafts))
	for i, d := range drafts {
		recipients[i] = d.recipient
	}
	prefs, err := preferencesOf(ctx, tx, recipients)
	if err != nil {
		return err
	}

	kept := drafts[:0:0]
	for _, d := range drafts {
		if p, ok := prefs[d.recipient]; ok && !p.Wants(d.kind) {
			filtered(ctx, d.kind, "preference", 1)
			continue
		}
		kept = append(kept, d)
	}

	written, err := s.write(ctx, tx, kept)
	if err != nil {
		return err
	}

	seen := map[models.Kind]bool{}
	for _, d := range kept {
		if seen[d.kind] {
			continue
		}
		seen[d.kind] = true
		if err := s.enqueueSent(ctx, tx, sent{
			kind: d.kind, subject: d.subject, channel: d.channel, count: written[d.kind],
		}); err != nil {
			return err
		}
	}

	return nil
}
