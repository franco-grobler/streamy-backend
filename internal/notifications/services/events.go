package services

import (
	"context"
	"database/sql"
	"fmt"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// ownersOf resolves channels to the users who own them, in one call. A
// channel users does not know is absent. Failing is returned rather than
// degraded: without the owner there is nobody to notify, so the event is
// redelivered once users answers again.
func (s *Service) ownersOf(
	ctx context.Context,
	channels ...uuid.UUID,
) (map[uuid.UUID]uuid.UUID, error) {
	ids := make([]string, len(channels))
	for i, c := range channels {
		ids[i] = c.String()
	}

	res, err := s.ports.Users.GetChannels(ctx, &userscontract.GetChannelsRequest{ChannelIds: ids})
	if err != nil {
		return nil, fmt.Errorf("notifications: resolve channel owners: %w", err)
	}

	out := make(map[uuid.UUID]uuid.UUID, len(channels))
	for _, c := range channels {
		if ch, ok := res.GetChannels()[c.String()]; ok {
			if owner, ok := parseID(ch.GetUserId()); ok {
				out[c] = owner
			}
		}
	}

	return out, nil
}

// OnCommentCreated tells the parent comment's author of a reply, and the
// video's creator of a comment on their video — but nobody of their own
// comment, and the creator only once when the reply is to them.
func (s *Service) OnCommentCreated(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *commentscontract.CommentsCommentCreated,
) error {
	comment, ok1 := parseID(p.GetCommentId())
	videoChannel, ok2 := parseID(p.GetVideoChannelId())
	if !ok1 || !ok2 {
		s.logger.WarnContext(ctx, "comment.created names no valid comment or channel",
			"comment_id", p.GetCommentId())
		return nil
	}
	video := optionalID(p.GetVideoId())
	author := optionalID(p.GetAuthorChannelId())
	parentAuthor := optionalID(p.GetParentAuthorChannelId())

	lookup := []uuid.UUID{videoChannel}
	if parentAuthor != nil {
		lookup = append(lookup, *parentAuthor)
	}
	if author != nil {
		lookup = append(lookup, *author)
	}
	owners, err := s.ownersOf(ctx, lookup...)
	if err != nil {
		return err
	}

	var commenter *uuid.UUID
	if author != nil {
		if u, ok := owners[*author]; ok {
			commenter = &u
		}
	}
	isCommenter := func(u uuid.UUID) bool { return commenter != nil && *commenter == u }

	var drafts []draft
	var replied *uuid.UUID
	if parentAuthor != nil {
		if u, ok := owners[*parentAuthor]; ok && !isCommenter(u) {
			replied = &u
			drafts = append(drafts, draft{
				recipient: u, kind: models.KindCommentReply, subject: comment,
				video: video, channel: author, comment: &comment,
			})
		}
	}
	if u, ok := owners[videoChannel]; ok && !isCommenter(u) && (replied == nil || *replied != u) {
		drafts = append(drafts, draft{
			recipient: u, kind: models.KindCommentOnVideo, subject: comment,
			video: video, channel: author, comment: &comment,
		})
	}

	return s.notify(ctx, tx, drafts)
}

// OnCommentFlagged tells the creator that moderation is waiting.
func (s *Service) OnCommentFlagged(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *commentscontract.CommentsCommentFlagged,
) error {
	comment, ok1 := parseID(p.GetCommentId())
	channel, ok2 := parseID(p.GetVideoChannelId())
	if !ok1 || !ok2 {
		s.logger.WarnContext(ctx, "comment.flagged names no valid comment or channel",
			"comment_id", p.GetCommentId())
		return nil
	}

	owners, err := s.ownersOf(ctx, channel)
	if err != nil {
		return err
	}
	owner, ok := owners[channel]
	if !ok {
		return nil
	}

	return s.notify(ctx, tx, []draft{{
		recipient: owner, kind: models.KindCommentFlagged, subject: comment,
		video: optionalID(p.GetVideoId()), channel: &channel, comment: &comment,
		body: p.GetCause().String(),
	}})
}

// OnJobFailed tells the creator their encode failed. The event names only
// the video, so its channel comes from video and its owner from users.
func (s *Service) OnJobFailed(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *transcodecontract.TranscodeJobFailed,
) error {
	video, ok := parseID(p.GetVideoId())
	if !ok {
		s.logger.WarnContext(ctx, "job.failed names no valid video", "video_id", p.GetVideoId())
		return nil
	}
	subject := video
	if job, ok := parseID(p.GetJobId()); ok {
		subject = job
	}

	res, err := s.ports.Video.GetVideos(ctx,
		&videocontract.GetVideosRequest{VideoIds: []string{video.String()}})
	if err != nil {
		return fmt.Errorf("notifications: find the failed video: %w", err)
	}
	v, ok := res.GetVideos()[video.String()]
	if !ok {
		return nil
	}
	channel, ok := parseID(v.GetChannelId())
	if !ok {
		return nil
	}

	owners, err := s.ownersOf(ctx, channel)
	if err != nil {
		return err
	}
	owner, ok := owners[channel]
	if !ok {
		return nil
	}

	return s.notify(ctx, tx, []draft{{
		recipient: owner, kind: models.KindTranscodeFailed, subject: subject,
		video: &video, channel: &channel, body: p.GetReason(),
	}})
}

// OnSubscriptionCreated tells the creator of a new subscriber. A viewer who
// unsubscribes and subscribes again is not announced twice: the inbox is
// unique on recipient, kind and subject.
func (s *Service) OnSubscriptionCreated(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *engagementcontract.EngagementSubscriptionCreated,
) error {
	channel, ok1 := parseID(p.GetChannelId())
	subscriber, ok2 := parseID(p.GetSubscriberId())
	if !ok1 || !ok2 {
		s.logger.WarnContext(ctx, "subscription.created names no valid channel or subscriber",
			"channel_id", p.GetChannelId(), "subscriber_id", p.GetSubscriberId())
		return nil
	}

	owners, err := s.ownersOf(ctx, channel)
	if err != nil {
		return err
	}
	owner, ok := owners[channel]
	if !ok || owner == subscriber {
		return nil
	}

	return s.notify(ctx, tx, []draft{{
		recipient: owner, kind: models.KindNewSubscriber, subject: subscriber, channel: &channel,
	}})
}

// OnSubscriptionDeleted drops the viewer's bell level for the channel: the
// relationship it hung off is gone, so resubscribing starts from the
// default. A level set after the unsubscribe happened survives a stale,
// late-arriving event, and a redelivery deletes nothing.
func (s *Service) OnSubscriptionDeleted(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *engagementcontract.EngagementSubscriptionDeleted,
) error {
	channel, ok1 := parseID(p.GetChannelId())
	subscriber, ok2 := parseID(p.GetSubscriberId())
	if !ok1 || !ok2 {
		s.logger.WarnContext(ctx, "subscription.deleted names no valid channel or subscriber",
			"channel_id", p.GetChannelId(), "subscriber_id", p.GetSubscriberId())
		return nil
	}

	_, err := tx.ExecContext(ctx, `delete from notification.subscriptions
		where channel_id = $1 and user_id = $2 and updated_at <= $3`,
		channel.String(), subscriber.String(), occurredAt(p.GetOccurredAt(), msg))

	return wrap("drop bell level", err)
}

// unreadDeleted lowers the unread counts of the owners of deleted rows.
const unreadDeleted = `update notification.unread_counts c
	set count = greatest(c.count - d.n, 0)
	from (select recipient_id, count(*) as n from deleted where read_at is null
		group by recipient_id) d
	where c.user_id = d.recipient_id`

// OnVideoDeleted removes notifications about the video, with their queued
// pushes and their place in the badge, and cancels its fan-out. The job row
// is written even when none exists, so a video.published delivered after
// the deletion finds it and does not fan out a video that is gone.
func (s *Service) OnVideoDeleted(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoDeleted,
) error {
	video, ok := parseID(p.GetVideoId())
	if !ok {
		s.logger.WarnContext(ctx, "video.deleted names no valid video", "video_id", p.GetVideoId())
		return nil
	}
	channel := optionalID(p.GetChannelId())
	if channel == nil {
		channel = &uuid.UUID{}
	}

	if _, err := tx.ExecContext(ctx, `insert into notification.fanout_jobs
			(id, video_id, channel_id, state, occurred_at, created_at, completed_at)
		values ($1, $2, $3, 'cancelled', $4, $5, $5)
		on conflict (video_id) do update set state = 'cancelled',
			lease_owner = null, lease_expires_at = null,
			completed_at = coalesce(notification.fanout_jobs.completed_at, excluded.completed_at)
		where notification.fanout_jobs.state in ('pending', 'running')`,
		uuid.NewV7().String(), video.String(), channel.String(),
		occurredAt(p.GetOccurredAt(), msg), s.clock()); err != nil {
		return wrap("cancel fan-out", err)
	}

	_, err := tx.ExecContext(ctx, `with deleted as (
			delete from notification.notifications where video_id = $1
			returning id, recipient_id, read_at
		), pushes as (
			delete from notification.delivery_attempts a using deleted
			where a.notification_id = deleted.id
		)
		`+unreadDeleted, video.String())

	return wrap("remove notifications about a video", err)
}

// OnProfileDeleted erases everything held about the user: their inbox,
// counter, preferences, levels, devices and queued pushes. Their channels go
// too, so other viewers' levels for them are dropped and any fan-out of
// theirs is cancelled.
func (s *Service) OnProfileDeleted(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *userscontract.UsersProfileDeleted,
) error {
	user, ok := parseID(p.GetUserId())
	if !ok {
		s.logger.WarnContext(ctx, "profile.deleted names no valid user", "user_id", p.GetUserId())
		return nil
	}

	var channels []uuid.UUID
	for _, raw := range p.GetChannelIds() {
		if id, ok := parseID(raw); ok {
			channels = append(channels, id)
		}
	}

	statements := []struct {
		what string
		sql  string
		arg  any
	}{
		{"inbox", `delete from notification.notifications where recipient_id = $1`, user.String()},
		{
			"unread count",
			`delete from notification.unread_counts where user_id = $1`,
			user.String(),
		},
		{"preferences", `delete from notification.preferences where user_id = $1`, user.String()},
		{"levels", `delete from notification.subscriptions where user_id = $1`, user.String()},
		{"devices", `delete from notification.devices where user_id = $1`, user.String()},
		{
			"pushes",
			`delete from notification.delivery_attempts where recipient_id = $1`,
			user.String(),
		},
		{
			"levels for the user's channels",
			`delete from notification.subscriptions where channel_id = any($1::uuid[])`,
			pg.UUIDs(channels),
		},
		{
			"fan-outs of the user's channels",
			`update notification.fanout_jobs set state = 'cancelled', lease_owner = null,
				lease_expires_at = null
			where channel_id = any($1::uuid[]) and state in ('pending', 'running')`,
			pg.UUIDs(channels),
		},
	}
	for _, st := range statements {
		if _, err := tx.ExecContext(ctx, st.sql, st.arg); err != nil {
			return wrap("erase "+st.what, err)
		}
	}

	return nil
}
