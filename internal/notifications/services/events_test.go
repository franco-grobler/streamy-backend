package services_test

import (
	"context"
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	nt "github.com/franco-grobler/streamy-backend/internal/notifications/notificationstest"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

func inbox(t *testing.T, e *nt.Env, user uuid.UUID) []models.Notification {
	t.Helper()
	items, _, err := e.Service.ListInbox(t.Context(), user, models.InboxFilter{Limit: 100})
	require.NoError(t, err)

	return items
}

func unread(t *testing.T, e *nt.Env, user uuid.UUID) int64 {
	t.Helper()
	n, err := e.Service.UnreadCount(t.Context(), user)
	require.NoError(t, err)

	return n
}

// cast is a creator with a video, a commenter and a parent author, each
// with a channel.
type cast struct {
	creator, commenter, parent                      uuid.UUID
	creatorChannel, commenterChannel, parentChannel uuid.UUID
	video                                           uuid.UUID
}

func newCast(e *nt.Env) cast {
	c := cast{creator: uuid.NewV7(), commenter: uuid.NewV7(), parent: uuid.NewV7()}
	c.creatorChannel = e.Users.Channel(c.creator, "Creator")
	c.commenterChannel = e.Users.Channel(c.commenter, "Commenter")
	c.parentChannel = e.Users.Channel(c.parent, "Parent")
	c.video = e.Video.Add(c.creatorChannel, "The video")

	return c
}

// A reply notifies the parent's author and the creator, once each, and the
// redelivered event changes nothing.
func TestCommentCreatedNotifiesCreatorAndParentAuthor(t *testing.T) {
	e := nt.New(t)
	c := newCast(e)
	comment := uuid.NewV7()

	p := &commentscontract.CommentsCommentCreated{
		CommentId: comment.String(), VideoId: c.video.String(),
		VideoChannelId: c.creatorChannel.String(), AuthorChannelId: c.commenterChannel.String(),
		ParentId: uuid.NewV7().String(), ParentAuthorChannelId: c.parentChannel.String(),
	}
	msg := e.Message(t, commentscontract.SubjectCommentCreated, p)
	for range 2 {
		require.NoError(t, nt.Deliver(e, "notifications.comment-created", msg,
			e.Service.OnCommentCreated))
	}

	reply := inbox(t, e, c.parent)
	require.Len(t, reply, 1)
	assert.Equal(t, models.KindCommentReply, reply[0].Kind)
	assert.Equal(t, comment, reply[0].SubjectID)
	assert.Equal(t, &comment, reply[0].CommentID)
	assert.Equal(t, &c.video, reply[0].VideoID)
	assert.Equal(t, &c.commenterChannel, reply[0].ChannelID)

	onVideo := inbox(t, e, c.creator)
	require.Len(t, onVideo, 1)
	assert.Equal(t, models.KindCommentOnVideo, onVideo[0].Kind)
	assert.Empty(t, inbox(t, e, c.commenter), "nobody hears of their own comment")
	assert.Equal(t, int64(1), unread(t, e, c.creator))

	sent := sentEvents(t, e)
	require.Len(t, sent, 2, "one notification.sent per kind written")
	for _, s := range sent {
		assert.Equal(t, int32(1), s.GetRecipientCount())
		assert.Empty(t, s.GetFanoutJobId())
	}
}

// A creator replying on their own video's thread, or replied to on it, is
// told once.
func TestCommentCreatedEdgeCases(t *testing.T) {
	e := nt.New(t)
	c := newCast(e)

	// The creator replies to a comment on their own video: only the parent
	// author hears.
	nt.Apply(t, e, commentscontract.SubjectCommentCreated, &commentscontract.CommentsCommentCreated{
		CommentId: uuid.NewV7().String(), VideoId: c.video.String(),
		VideoChannelId: c.creatorChannel.String(), AuthorChannelId: c.creatorChannel.String(),
		ParentAuthorChannelId: c.parentChannel.String(),
	}, e.Service.OnCommentCreated)
	assert.Len(t, inbox(t, e, c.parent), 1)
	assert.Empty(t, inbox(t, e, c.creator))

	// Someone replies to the creator's comment: the creator hears once, as
	// a reply.
	nt.Apply(t, e, commentscontract.SubjectCommentCreated, &commentscontract.CommentsCommentCreated{
		CommentId: uuid.NewV7().String(), VideoId: c.video.String(),
		VideoChannelId: c.creatorChannel.String(), AuthorChannelId: c.commenterChannel.String(),
		ParentAuthorChannelId: c.creatorChannel.String(),
	}, e.Service.OnCommentCreated)
	got := inbox(t, e, c.creator)
	require.Len(t, got, 1)
	assert.Equal(t, models.KindCommentReply, got[0].Kind)

	// A malformed event is acknowledged and dropped.
	nt.Apply(t, e, commentscontract.SubjectCommentCreated,
		&commentscontract.CommentsCommentCreated{CommentId: "x"}, e.Service.OnCommentCreated)

	// An unknown channel has nobody to tell.
	nt.Apply(t, e, commentscontract.SubjectCommentCreated, &commentscontract.CommentsCommentCreated{
		CommentId: uuid.NewV7().String(), VideoChannelId: uuid.NewV7().String(),
	}, e.Service.OnCommentCreated)
	assert.Equal(t, 2, e.Count(t, `select count(*) from notification.notifications`))
}

// When users cannot say who owns a channel, the event is refused and the
// processed mark rolls back, so the redelivery after users recovers works.
func TestConsumersRetryWhenUsersFails(t *testing.T) {
	e := nt.New(t)
	c := newCast(e)
	p := &commentscontract.CommentsCommentFlagged{
		CommentId:      uuid.NewV7().String(),
		VideoId:        c.video.String(),
		VideoChannelId: c.creatorChannel.String(),
		Cause:          commentscontract.FlagCause_FLAG_CAUSE_REPORTED,
	}
	msg := e.Message(t, commentscontract.SubjectCommentFlagged, p)

	e.Users.SetErr(nt.Unavailable)
	require.Error(
		t,
		nt.Deliver(e, "notifications.comment-flagged", msg, e.Service.OnCommentFlagged),
	)
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.processed_events`))

	e.Users.SetErr(nil)
	require.NoError(t, nt.Deliver(e, "notifications.comment-flagged", msg,
		e.Service.OnCommentFlagged))
	got := inbox(t, e, c.creator)
	require.Len(t, got, 1)
	assert.Equal(t, models.KindCommentFlagged, got[0].Kind)
	assert.Equal(t, "FLAG_CAUSE_REPORTED", got[0].Body)

	for _, h := range []error{
		errOf(t, e, &commentscontract.CommentsCommentCreated{
			CommentId: uuid.NewV7().String(), VideoChannelId: c.creatorChannel.String(),
		}, e.Service.OnCommentCreated),
		errOf(t, e, &engagementcontract.EngagementSubscriptionCreated{
			ChannelId: c.creatorChannel.String(), SubscriberId: uuid.NewV7().String(),
		}, e.Service.OnSubscriptionCreated),
	} {
		assert.Error(t, h)
	}
}

// applyErr runs a consumer in a transaction and returns its error.
func applyErr[PT proto.Message](
	t *testing.T,
	e *nt.Env,
	p PT,
	h func(context.Context, *sql.Tx, bus.Message, PT) error,
) error {
	t.Helper()
	msg := e.Message(t, "test", p)

	return pg.InTx(t.Context(), e.DB.DB, func(tx *sql.Tx) error {
		return h(t.Context(), tx, msg, p)
	})
}

// errOf runs a consumer with users failing and returns its error.
func errOf[PT proto.Message](
	t *testing.T,
	e *nt.Env,
	p PT,
	h func(context.Context, *sql.Tx, bus.Message, PT) error,
) error {
	t.Helper()
	e.Users.SetErr(nt.Unavailable)
	defer e.Users.SetErr(nil)

	return applyErr(t, e, p, h)
}

func TestCommentFlaggedEdgeCases(t *testing.T) {
	e := nt.New(t)
	nt.Apply(t, e, commentscontract.SubjectCommentFlagged,
		&commentscontract.CommentsCommentFlagged{CommentId: "bad"}, e.Service.OnCommentFlagged)
	nt.Apply(t, e, commentscontract.SubjectCommentFlagged, &commentscontract.CommentsCommentFlagged{
		CommentId: uuid.NewV7().String(), VideoChannelId: uuid.NewV7().String(),
	}, e.Service.OnCommentFlagged)
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.notifications`))
}

// A failed encode reaches the video's creator, found through video and
// users; one about a video that no longer exists reaches nobody.
func TestJobFailedNotifiesTheCreator(t *testing.T) {
	e := nt.New(t)
	c := newCast(e)
	job := uuid.NewV7()

	nt.Apply(t, e, transcodecontract.SubjectJobFailed, &transcodecontract.TranscodeJobFailed{
		JobId: job.String(), VideoId: c.video.String(), Reason: "corrupt source", Attempts: 3,
	}, e.Service.OnJobFailed)

	got := inbox(t, e, c.creator)
	require.Len(t, got, 1)
	assert.Equal(t, models.KindTranscodeFailed, got[0].Kind)
	assert.Equal(t, job, got[0].SubjectID)
	assert.Equal(t, "corrupt source", got[0].Body)
	assert.Equal(t, &c.video, got[0].VideoID)

	// No job id: the video is the subject.
	other := e.Video.Add(c.creatorChannel, "Other")
	nt.Apply(t, e, transcodecontract.SubjectJobFailed,
		&transcodecontract.TranscodeJobFailed{VideoId: other.String()}, e.Service.OnJobFailed)
	got = inbox(t, e, c.creator)
	require.Len(t, got, 2)
	assert.Equal(t, other, got[0].SubjectID)

	for _, p := range []*transcodecontract.TranscodeJobFailed{
		{VideoId: "bad"},
		{VideoId: uuid.NewV7().String()},
		{VideoId: e.Video.Add(uuid.NewV7(), "Orphan").String()},
	} {
		nt.Apply(t, e, transcodecontract.SubjectJobFailed, p, e.Service.OnJobFailed)
	}
	assert.Equal(t, 2, e.Count(t, `select count(*) from notification.notifications`))

	e.Video.SetErr(nt.Unavailable)
	assert.Error(t, applyErr(t, e, &transcodecontract.TranscodeJobFailed{
		VideoId: c.video.String(),
	}, e.Service.OnJobFailed), "video failing is retried")
	e.Video.SetErr(nil)
	assert.Error(t, errOf(t, e, &transcodecontract.TranscodeJobFailed{
		VideoId: c.video.String(), JobId: uuid.NewV7().String(),
	}, e.Service.OnJobFailed), "users failing is retried")
}

// A video whose channel id is malformed reaches nobody.
func TestJobFailedForAVideoWithABadChannel(t *testing.T) {
	e := nt.New(t)
	video := e.Video.Add(uuid.NewV7(), "x")
	e.Video.Corrupt(video)
	nt.Apply(t, e, transcodecontract.SubjectJobFailed,
		&transcodecontract.TranscodeJobFailed{VideoId: video.String()}, e.Service.OnJobFailed)
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.notifications`))
}

// A new subscriber is announced to the creator once, however often they
// resubscribe, and a creator subscribing to themselves is not announced.
func TestSubscriptionCreatedNotifiesTheCreator(t *testing.T) {
	e := nt.New(t)
	c := newCast(e)
	viewer := uuid.NewV7()

	for range 2 {
		nt.Apply(t, e, engagementcontract.SubjectSubscriptionCreated,
			&engagementcontract.EngagementSubscriptionCreated{
				ChannelId: c.creatorChannel.String(), SubscriberId: viewer.String(),
			}, e.Service.OnSubscriptionCreated)
	}
	got := inbox(t, e, c.creator)
	require.Len(t, got, 1)
	assert.Equal(t, models.KindNewSubscriber, got[0].Kind)
	assert.Equal(t, viewer, got[0].SubjectID)
	assert.Equal(t, &c.creatorChannel, got[0].ChannelID)
	assert.Len(t, sentEvents(t, e), 1, "the repeat wrote nothing and announced nothing")

	for _, p := range []*engagementcontract.EngagementSubscriptionCreated{
		{ChannelId: c.creatorChannel.String(), SubscriberId: c.creator.String()},
		{ChannelId: "bad", SubscriberId: viewer.String()},
		{ChannelId: uuid.NewV7().String(), SubscriberId: viewer.String()},
	} {
		nt.Apply(t, e, engagementcontract.SubjectSubscriptionCreated, p,
			e.Service.OnSubscriptionCreated)
	}
	assert.Equal(t, 1, e.Count(t, `select count(*) from notification.notifications`))
}

// Opting out of a kind stops it being written.
func TestPreferencesOptOutOfAKind(t *testing.T) {
	e := nt.New(t)
	c := newCast(e)
	_, err := e.Service.ReplacePreferences(t.Context(), c.creator, models.Preferences{
		DefaultLevel: models.LevelAll,
		Kinds:        map[models.Kind]bool{models.KindNewSubscriber: false},
	})
	require.NoError(t, err)

	nt.Apply(t, e, engagementcontract.SubjectSubscriptionCreated,
		&engagementcontract.EngagementSubscriptionCreated{
			ChannelId: c.creatorChannel.String(), SubscriberId: uuid.NewV7().String(),
		}, e.Service.OnSubscriptionCreated)
	assert.Empty(t, inbox(t, e, c.creator))
	assert.Empty(t, e.Events(t, notificationscontract.SubjectNotificationSent))
}

// An unsubscribe drops the level; a stale one, older than a level chosen
// since, does not; and a redelivery is a no-op.
func TestSubscriptionDeletedDropsTheLevel(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	viewer := uuid.NewV7()
	channel := e.Users.Channel(uuid.NewV7(), "Channel")

	_, err := e.Service.SetLevel(ctx, viewer, channel, models.LevelAll)
	require.NoError(t, err)

	stale := &engagementcontract.EngagementSubscriptionDeleted{
		ChannelId: channel.String(), SubscriberId: viewer.String(),
		OccurredAt: timestamppb.New(e.Clock.Now().Add(-time.Hour)),
	}
	nt.Apply(t, e, engagementcontract.SubjectSubscriptionDeleted, stale,
		e.Service.OnSubscriptionDeleted)
	level, ok, err := e.Service.GetLevel(ctx, viewer, channel)
	require.NoError(t, err)
	assert.True(t, ok, "a stale unsubscribe leaves a newer level alone")
	assert.Equal(t, models.LevelAll, level)

	e.Clock.Advance(time.Minute)
	current := &engagementcontract.EngagementSubscriptionDeleted{
		ChannelId: channel.String(), SubscriberId: viewer.String(),
	}
	msg := e.Message(t, engagementcontract.SubjectSubscriptionDeleted, current)
	for range 2 {
		require.NoError(t, nt.Deliver(e, "notifications.subscription-deleted", msg,
			e.Service.OnSubscriptionDeleted))
	}
	_, ok, err = e.Service.GetLevel(ctx, viewer, channel)
	require.NoError(t, err)
	assert.False(t, ok, "resubscribing starts from the default")

	nt.Apply(t, e, engagementcontract.SubjectSubscriptionDeleted,
		&engagementcontract.EngagementSubscriptionDeleted{ChannelId: "bad"},
		e.Service.OnSubscriptionDeleted)
}

// A deleted profile takes everything held about the user, and other
// viewers' levels for their channels, and cancels their channels' fan-outs.
func TestProfileDeletedErasesTheUser(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	c := newCast(e)

	nt.Apply(t, e, engagementcontract.SubjectSubscriptionCreated,
		&engagementcontract.EngagementSubscriptionCreated{
			ChannelId: c.creatorChannel.String(), SubscriberId: c.commenter.String(),
		}, e.Service.OnSubscriptionCreated)
	_, err := e.Service.ReplacePreferences(ctx, c.creator, models.DefaultPreferences())
	require.NoError(t, err)
	_, err = e.Service.SetLevel(ctx, c.creator, c.parentChannel, models.LevelAll)
	require.NoError(t, err)
	_, err = e.Service.SetLevel(ctx, c.commenter, c.creatorChannel, models.LevelAll)
	require.NoError(t, err)
	_, err = e.Service.RegisterDevice(ctx, c.creator,
		models.NewDevice{Platform: models.PlatformIOS, Token: "tok"})
	require.NoError(t, err)
	e.Engagement.Subscribe(c.creatorChannel, 5)
	publish(t, e, publication(c.creatorChannel, nil))

	nt.Apply(t, e, userscontract.SubjectProfileDeleted, &userscontract.UsersProfileDeleted{
		UserId: c.creator.String(), ChannelIds: []string{c.creatorChannel.String(), "bad"},
	}, e.Service.OnProfileDeleted)

	for table, column := range map[string]string{
		"notifications": "recipient_id", "unread_counts": "user_id", "preferences": "user_id",
		"subscriptions": "user_id", "devices": "user_id", "delivery_attempts": "recipient_id",
	} {
		assert.Equal(t, 0, e.Count(t, `select count(*) from notification.`+table+
			` where `+column+` = $1`, c.creator), table)
	}
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.subscriptions
		where channel_id = $1`, c.creatorChannel))
	assert.Equal(t, 1, e.Count(t, `select count(*) from notification.fanout_jobs
		where state = 'cancelled'`))

	nt.Apply(t, e, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: "bad"}, e.Service.OnProfileDeleted)
}

// Events whose ids do not parse are dropped by every consumer.
func TestMalformedEventsAreDropped(t *testing.T) {
	e := nt.New(t)
	nt.Apply(t, e, videocontract.SubjectPublished,
		&videocontract.VideoPublished{VideoId: uuid.NewV7().String(), ChannelId: "x"},
		e.Service.OnVideoPublished)
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.fanout_jobs`))
}
