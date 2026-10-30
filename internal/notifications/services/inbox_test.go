package services_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	nt "github.com/franco-grobler/streamy-backend/internal/notifications/notificationstest"
	"github.com/franco-grobler/streamy-backend/internal/notifications/services"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
)

// seed gives user n new-subscriber notifications, oldest first.
func seed(t *testing.T, e *nt.Env, user uuid.UUID, n int) uuid.UUID {
	t.Helper()
	channel := e.Users.Channel(user, "Mine")
	for range n {
		nt.Apply(t, e, engagementcontract.SubjectSubscriptionCreated,
			&engagementcontract.EngagementSubscriptionCreated{
				ChannelId: channel.String(), SubscriberId: uuid.NewV7().String(),
			}, e.Service.OnSubscriptionCreated)
	}

	return channel
}

func TestInboxPagesNewestFirst(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	user := uuid.NewV7()
	seed(t, e, user, 5)
	seed(t, e, uuid.NewV7(), 2) // Someone else's.

	page, more, err := e.Service.ListInbox(ctx, user, models.InboxFilter{Limit: 3})
	require.NoError(t, err)
	assert.True(t, more)
	require.Len(t, page, 3)
	assert.Greater(t, page[0].ID.Compare(page[1].ID), 0, "newest first")

	rest, more, err := e.Service.ListInbox(ctx, user,
		models.InboxFilter{Limit: 3, Before: &page[2].ID})
	require.NoError(t, err)
	assert.False(t, more)
	assert.Len(t, rest, 2)

	_, err = e.Service.MarkRead(ctx, user, page[0].ID)
	require.NoError(t, err)
	unreadOnly, _, err := e.Service.ListInbox(ctx, user,
		models.InboxFilter{Limit: 10, UnreadOnly: true})
	require.NoError(t, err)
	assert.Len(t, unreadOnly, 4)

	empty, more, err := e.Service.ListInbox(ctx, uuid.NewV7(), models.InboxFilter{})
	require.NoError(t, err)
	assert.False(t, more)
	assert.Empty(t, empty)
}

// The badge follows every change to the inbox.
func TestUnreadCountTracksTheInbox(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	user := uuid.NewV7()
	seed(t, e, user, 4)
	items := inbox(t, e, user)
	assert.Equal(t, int64(4), unread(t, e, user))

	n, err := e.Service.MarkRead(ctx, user, items[0].ID)
	require.NoError(t, err)
	assert.True(t, n.Read())
	assert.Equal(t, int64(3), unread(t, e, user))

	again, err := e.Service.MarkRead(ctx, user, items[0].ID)
	require.NoError(t, err)
	assert.Equal(t, n.ReadAt, again.ReadAt, "marking twice changes nothing")
	assert.Equal(t, int64(3), unread(t, e, user))

	require.NoError(t, e.Service.Dismiss(ctx, user, items[0].ID), "a read one")
	assert.Equal(t, int64(3), unread(t, e, user))
	require.NoError(t, e.Service.Dismiss(ctx, user, items[1].ID), "an unread one")
	assert.Equal(t, int64(2), unread(t, e, user))

	left, err := e.Service.MarkAllRead(ctx, user)
	require.NoError(t, err)
	assert.Equal(t, int64(0), left)
	assert.Equal(t, int64(0), unread(t, e, user))

	counts, err := e.Service.UnreadCounts(ctx, []uuid.UUID{user, uuid.NewV7()})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]int64{user: 0}, counts)

	none, err := e.Service.MarkAllRead(ctx, uuid.NewV7())
	require.NoError(t, err)
	assert.Equal(t, int64(0), none, "a user with no counter")
}

// Another user's notification is not found, whatever its id.
func TestInboxIsTheCallersOwn(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	owner, stranger := uuid.NewV7(), uuid.NewV7()
	seed(t, e, owner, 1)
	id := inbox(t, e, owner)[0].ID

	_, err := e.Service.MarkRead(ctx, stranger, id)
	require.ErrorIs(t, err, models.ErrNotFound)
	require.ErrorIs(t, e.Service.Dismiss(ctx, stranger, id), models.ErrNotFound)
	assert.Equal(t, int64(1), unread(t, e, owner))
}

// Hydration labels with video titles and thumbnails, falls back to the
// channel, and degrades to no labels when a port fails.
func TestHydrate(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	c := newCast(e)
	e.Engagement.Add(c.creatorChannel, c.commenter)
	publish(t, e, publication(c.creatorChannel, nil))
	drain(t, e.Service)
	seed(t, e, c.commenter, 1)

	items := inbox(t, e, c.commenter)
	require.Len(t, items, 2)

	// The publication's video is unknown to the fake; the channel labels it.
	display := e.Service.Hydrate(ctx, items)
	byKind := map[models.Kind]models.Display{}
	for _, n := range items {
		byKind[n.Kind] = display[n.ID]
	}
	assert.Equal(t, "Creator", byKind[models.KindVideoPublished].Title)
	assert.Contains(t, byKind[models.KindVideoPublished].ThumbnailURL, c.creatorChannel.String())

	nt.Apply(t, e, "t", commentOn(c), e.Service.OnCommentCreated)
	items = inbox(t, e, c.creator)
	display = e.Service.Hydrate(ctx, items)
	assert.Equal(t, "The video", display[items[0].ID].Title)
	assert.Contains(t, display[items[0].ID].ThumbnailURL, c.video.String())

	e.Video.SetErr(nt.Unavailable)
	e.Users.SetErr(nt.Unavailable)
	assert.Empty(t, e.Service.Hydrate(ctx, items), "degrades rather than fails")
	assert.Empty(t, e.Service.Hydrate(ctx, nil))
}

func TestPreferences(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	user := uuid.NewV7()

	p, err := e.Service.GetPreferences(ctx, user)
	require.NoError(t, err)
	assert.Equal(t, models.DefaultPreferences(), p)

	want := models.Preferences{
		DefaultLevel: models.LevelAll,
		Kinds:        map[models.Kind]bool{models.KindCommentReply: false},
		Push:         false, Email: true,
		QuietHoursStart: "22:00", QuietHoursEnd: "07:00", TimeZone: "Africa/Johannesburg",
	}
	stored, err := e.Service.ReplacePreferences(ctx, user, want)
	require.NoError(t, err)
	assert.Equal(t, want, stored)

	got, err := e.Service.GetPreferences(ctx, user)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.False(t, got.Wants(models.KindCommentReply))
	assert.True(t, got.Wants(models.KindNewSubscriber))

	// Replaced whole: what is omitted goes back to empty.
	stored, err = e.Service.ReplacePreferences(ctx, user,
		models.Preferences{DefaultLevel: models.LevelNone})
	require.NoError(t, err)
	assert.Equal(
		t,
		models.Preferences{DefaultLevel: models.LevelNone, Kinds: map[models.Kind]bool{}},
		stored,
	)

	for field, bad := range map[string]models.Preferences{
		"defaultLevel":  {DefaultLevel: "loud"},
		"kinds":         {DefaultLevel: models.LevelAll, Kinds: map[models.Kind]bool{"spam": true}},
		"quietHoursEnd": {DefaultLevel: models.LevelAll, QuietHoursStart: "22:00"},
		"timeZone":      {DefaultLevel: models.LevelAll, TimeZone: "Mars/Olympus"},
		"quietHoursStart": {
			DefaultLevel: models.LevelAll, QuietHoursStart: "25:00", QuietHoursEnd: "07:00",
		},
	} {
		_, err := e.Service.ReplacePreferences(ctx, user, bad)
		var invalid *models.InvalidError
		require.ErrorAs(t, err, &invalid, field)
		assert.Equal(t, field, invalid.Field)
		assert.ErrorIs(t, err, models.ErrInvalid)
		assert.NotEmpty(t, invalid.Error())
	}
}

func TestDevices(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	alice, bob := uuid.NewV7(), uuid.NewV7()

	d, err := e.Service.RegisterDevice(ctx, alice,
		models.NewDevice{Platform: models.PlatformAndroid, Token: "t1", Name: "Pixel"})
	require.NoError(t, err)
	assert.Equal(t, alice, d.UserID)
	assert.Equal(t, "Pixel", d.Name)
	assert.Equal(t, e.Clock.Now(), d.RegisteredAt)
	assert.Nil(t, d.LastDeliveryAt)

	// The same token again, from another user: the device moves.
	moved, err := e.Service.RegisterDevice(ctx, bob,
		models.NewDevice{Platform: models.PlatformAndroid, Token: "t1"})
	require.NoError(t, err)
	assert.Equal(t, d.ID, moved.ID)
	assert.Equal(t, bob, moved.UserID)
	assert.Empty(t, moved.Name)

	require.ErrorIs(t, e.Service.DeregisterDevice(ctx, alice, d.ID), models.ErrNotFound)
	require.NoError(t, e.Service.DeregisterDevice(ctx, bob, d.ID))
	require.ErrorIs(t, e.Service.DeregisterDevice(ctx, bob, d.ID), models.ErrNotFound)
}

func TestLevels(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	viewer := uuid.NewV7()
	channel := e.Users.Channel(uuid.NewV7(), "Channel")

	sub, err := e.Service.SetLevel(ctx, viewer, channel, models.LevelNone)
	require.NoError(t, err)
	assert.Equal(t, models.Subscription{ChannelID: channel, Level: models.LevelNone}, sub)
	_, err = e.Service.SetLevel(ctx, viewer, channel, models.LevelAll)
	require.NoError(t, err)
	level, ok, err := e.Service.GetLevel(ctx, viewer, channel)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, models.LevelAll, level)

	require.NoError(t, e.Service.ResetLevel(ctx, viewer, channel))
	require.NoError(t, e.Service.ResetLevel(ctx, viewer, channel), "resetting twice is fine")
	_, ok, err = e.Service.GetLevel(ctx, viewer, channel)
	require.NoError(t, err)
	assert.False(t, ok)

	_, err = e.Service.SetLevel(ctx, viewer, uuid.NewV7(), models.LevelAll)
	require.ErrorIs(t, err, models.ErrNotFound)
	require.ErrorIs(t, e.Service.ResetLevel(ctx, viewer, uuid.NewV7()), models.ErrNotFound)
	_, err = e.Service.SetLevel(ctx, viewer, channel, "loud")
	require.ErrorIs(t, err, models.ErrInvalid)

	// users unreachable: the level is stored without the check.
	e.Users.SetErr(nt.Unavailable)
	unchecked := uuid.NewV7()
	_, err = e.Service.SetLevel(ctx, viewer, unchecked, models.LevelAll)
	require.NoError(t, err)
	_, ok, err = e.Service.GetLevel(ctx, viewer, unchecked)
	require.NoError(t, err)
	assert.True(t, ok)
}

// The inbox is pruned on a rolling window, with the badge kept in step and
// queued pushes for pruned rows removed.
func TestPruneKeepsTheRollingWindow(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	user := uuid.NewV7()
	_, err := e.Service.RegisterDevice(ctx, user,
		models.NewDevice{Platform: models.PlatformWeb, Token: "w"})
	require.NoError(t, err)

	seed(t, e, user, 3)
	_, err = e.Service.MarkRead(ctx, user, inbox(t, e, user)[0].ID)
	require.NoError(t, err)
	e.Clock.Advance(e.Config.Inbox.Retention + time.Hour)
	seed(t, e, user, 1)
	assert.Equal(t, int64(3), unread(t, e, user))

	config := e.Config
	config.Inbox.PruneBatch = 2
	svc := e.Build(t, config)
	n, err := svc.Prune(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n, "a batch at a time")
	n, err = svc.Prune(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	n, err = svc.Prune(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	assert.Len(t, inbox(t, e, user), 1)
	assert.Equal(t, int64(1), unread(t, e, user))
	assert.Equal(t, 1, e.Count(t, `select count(*) from notification.delivery_attempts`))
}

func TestNewRequiresPorts(t *testing.T) {
	_, err := services.New(nil, services.Ports{}, nt.TestConfig())
	assert.Error(t, err)
}

// commentOn is a top-level comment by the commenter on the creator's video.
func commentOn(c cast) *commentscontract.CommentsCommentCreated {
	return &commentscontract.CommentsCommentCreated{
		CommentId: uuid.NewV7().String(), VideoId: c.video.String(),
		VideoChannelId: c.creatorChannel.String(), AuthorChannelId: c.commenterChannel.String(),
	}
}
