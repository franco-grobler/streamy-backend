package services_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	nt "github.com/franco-grobler/streamy-backend/internal/notifications/notificationstest"
	"github.com/franco-grobler/streamy-backend/internal/notifications/services"
	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// publication is a video.published for a new public video on channel.
func publication(channel uuid.UUID, category *uuid.UUID) *videocontract.VideoPublished {
	p := &videocontract.VideoPublished{
		VideoId:    uuid.NewV7().String(),
		ChannelId:  channel.String(),
		Visibility: videocontract.Visibility_VISIBILITY_PUBLIC,
	}
	if category != nil {
		p.CategoryId = category.String()
	}

	return p
}

// publish delivers p through the outbox consumer, as the bus would.
func publish(t *testing.T, e *nt.Env, p *videocontract.VideoPublished) {
	t.Helper()
	msg := e.Message(t, videocontract.SubjectPublished, p)
	require.NoError(
		t,
		nt.Deliver(e, "notifications.video-published", msg, e.Service.OnVideoPublished),
	)
}

// drain works every runnable job to completion with svc.
func drain(t *testing.T, svc *services.Service) {
	t.Helper()
	for {
		j, err := svc.ClaimJob(t.Context())
		require.NoError(t, err)
		if j == nil {
			return
		}
		require.NoError(t, svc.RunJob(t.Context(), j))
	}
}

func sentEvents(t *testing.T, e *nt.Env) []*notificationscontract.NotificationsNotificationSent {
	t.Helper()
	var out []*notificationscontract.NotificationsNotificationSent
	for _, ev := range e.Events(t, notificationscontract.SubjectNotificationSent) {
		var p notificationscontract.NotificationsNotificationSent
		nt.Decode(t, ev, &p)
		out = append(out, &p)
	}

	return out
}

// A channel with thousands of subscribers is fanned out a page at a time:
// one GetSubscriberIDs call, one GetViewerSignals call, one batched write
// and one notification.sent per page, never a call or a message per
// recipient, and every subscriber ends up with exactly one notification.
func TestFanoutThousandsOfSubscribersInPages(t *testing.T) {
	e := nt.New(t)
	config := e.Config
	config.Fanout.PageSize = 500
	svc := e.Build(t, config)

	creator := uuid.NewV7()
	channel := e.Users.Channel(creator, "Big channel")
	subscribers := e.Engagement.Subscribe(channel, 5000)

	p := publication(channel, nil)
	publish(t, e, p)
	drain(t, svc)

	assert.Equal(t, 5000, e.Count(t, `select count(*) from notification.notifications
		where subject_id = $1 and kind = 'video-published'`, p.GetVideoId()))
	assert.Equal(t, 5000, e.Count(t, `select count(distinct recipient_id)
		from notification.notifications`), "one notification per subscriber")
	assert.Equal(t, 5000, e.Count(t,
		`select count(*) from notification.unread_counts where count = 1`))

	assert.Equal(t, 10, e.Engagement.CallCount(), "one port call per page")
	for _, limit := range e.Engagement.Limits {
		assert.Equal(t, int32(500), limit)
	}
	assert.Equal(t, 10, e.Recommendations.Calls, "signals are batched per page")

	sent := sentEvents(t, e)
	require.Len(t, sent, 10, "one notification.sent per page, not per recipient")
	var total int32
	for _, s := range sent {
		assert.Equal(t, int32(500), s.GetRecipientCount())
		assert.Equal(t, notificationscontract.Kind_KIND_VIDEO_PUBLISHED, s.GetKind())
		assert.Equal(t, p.GetVideoId(), s.GetSubjectId())
		assert.Equal(t, channel.String(), s.GetChannelId())
		assert.NotEmpty(t, s.GetFanoutJobId())
		total += s.GetRecipientCount()
	}
	assert.Equal(t, int32(5000), total)

	var (
		state      string
		pages      int
		recipients int
	)
	require.NoError(t, e.DB.QueryRow(`select state, pages, recipients from notification.fanout_jobs
		where video_id = $1`, p.GetVideoId()).Scan(&state, &pages, &recipients))
	assert.Equal(t, "completed", state)
	assert.Equal(t, 10, pages)
	assert.Equal(t, 5000, recipients)

	// Every page's rows share the job, so they came from the job's batches.
	assert.Equal(t, 5000, e.Count(t, `select count(*) from notification.notifications n
		join notification.fanout_jobs j on j.id = n.fanout_job_id where j.video_id = $1`,
		p.GetVideoId()))
	_ = subscribers
}

// Redelivery of the publication finds the job and stops, and even a fan-out
// re-run from a lost cursor writes no second row, raises no badge twice and
// announces nothing it did not write.
func TestFanoutIsIdempotentUnderRedelivery(t *testing.T) {
	e := nt.New(t)
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	e.Engagement.Subscribe(channel, 350)

	p := publication(channel, nil)
	msg := e.Message(t, videocontract.SubjectPublished, p)
	for range 3 {
		require.NoError(t, nt.Deliver(e, "notifications.video-published", msg,
			e.Service.OnVideoPublished))
	}
	// A second event about the same video (not a redelivery, but the same
	// publication announced again) finds the job too.
	publish(t, e, p)
	assert.Equal(t, 1, e.Count(t, `select count(*) from notification.fanout_jobs`))

	drain(t, e.Service)
	assert.Equal(t, 350, e.Count(t, `select count(*) from notification.notifications`))
	before := len(sentEvents(t, e))
	assert.Equal(t, 4, before, "350 at 100 a page is four pages")

	// Lose the cursor, as a crash before it was recorded would.
	e.Exec(t, `update notification.fanout_jobs set state = 'pending', cursor = ''`)
	drain(t, e.Service)

	assert.Equal(t, 350, e.Count(t, `select count(*) from notification.notifications`))
	assert.Equal(t, 350, e.Count(t, `select count(*) from notification.unread_counts
		where count = 1`), "no badge counted a duplicate")
	assert.Len(t, sentEvents(t, e), before, "pages that wrote nothing announce nothing")
}

// A worker that dies mid fan-out loses its lease; another picks the job up
// at the recorded cursor, the pages already written are not written again,
// and the dead worker, should it wake, cannot write behind the new one.
func TestFanoutResumesAfterWorkerDies(t *testing.T) {
	e := nt.New(t)
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	e.Engagement.Subscribe(channel, 450)
	p := publication(channel, nil)
	publish(t, e, p)

	worker := e.Service
	j, err := worker.ClaimJob(t.Context())
	require.NoError(t, err)
	require.NotNil(t, j)
	assert.False(t, j.Resumed)

	for range 2 {
		done, err := worker.FanoutPage(t.Context(), j)
		require.NoError(t, err)
		assert.False(t, done)
	}
	assert.Equal(t, 200, e.Count(t, `select count(*) from notification.notifications`))

	// While the lease holds, nobody else may take the job.
	other := e.Build(t, e.Config)
	none, err := other.ClaimJob(t.Context())
	require.NoError(t, err)
	assert.Nil(t, none)

	// The worker dies; its lease lapses.
	e.Clock.Advance(e.Config.Fanout.Lease + time.Second)
	resumed, err := other.ClaimJob(t.Context())
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.True(t, resumed.Resumed, "a lapsed lease is a resumption")
	assert.Equal(t, 2, resumed.Pages)
	assert.Equal(t, j.Cursor, resumed.Cursor, "picked up at the recorded cursor")
	assert.Equal(t, 2, resumed.Leases)

	// The dead worker wakes and tries its next page: it writes nothing.
	_, err = worker.FanoutPage(t.Context(), j)
	require.ErrorIs(t, err, services.ErrLeaseLost)
	require.NoError(t, worker.RunJob(t.Context(), j), "a lost lease ends the run quietly")

	require.NoError(t, other.RunJob(t.Context(), resumed))
	assert.Equal(t, 450, e.Count(t, `select count(*) from notification.notifications`))
	assert.Equal(t, 450, e.Count(t, `select count(distinct recipient_id)
		from notification.notifications`))
	assert.Equal(t, "completed", jobState(t, e, p.GetVideoId()))
}

func jobState(t *testing.T, e *nt.Env, video string) string {
	t.Helper()
	var state string
	require.NoError(t, e.DB.QueryRow(
		`select state from notification.fanout_jobs where video_id = $1`, video).Scan(&state))

	return state
}

// A page whose subscriber call fails hands the job back at its cursor, and
// the next claim finishes it without counting a resumption.
func TestFanoutReleasesTheJobWhenEngagementFails(t *testing.T) {
	e := nt.New(t)
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	e.Engagement.Subscribe(channel, 250)
	e.Engagement.FailAt = 2
	p := publication(channel, nil)
	publish(t, e, p)

	j, err := e.Service.ClaimJob(t.Context())
	require.NoError(t, err)
	require.Error(t, e.Service.RunJob(t.Context(), j))
	assert.Equal(t, "pending", jobState(t, e, p.GetVideoId()))
	assert.Equal(t, 100, e.Count(t, `select count(*) from notification.notifications`))

	again, err := e.Service.ClaimJob(t.Context())
	require.NoError(t, err)
	require.NotNil(t, again)
	assert.False(t, again.Resumed)
	assert.Equal(t, 1, again.Pages)
	require.NoError(t, e.Service.RunJob(t.Context(), again))
	assert.Equal(t, 250, e.Count(t, `select count(*) from notification.notifications`))
}

// Bell levels, kind opt-outs and the personalised filter decide who is
// written, before the write.
func TestFanoutFiltersByLevelPreferencesAndSignals(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	category := uuid.NewV7()

	var (
		all, none, cold, warm, channelFan, categoryFan = uuid.NewV7(), uuid.NewV7(),
			uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		optedOut, defaultNone, unknown = uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	)
	e.Engagement.Add(channel, all, none, cold, warm, channelFan, categoryFan, optedOut,
		defaultNone, unknown)

	_, err := e.Service.SetLevel(ctx, all, channel, models.LevelAll)
	require.NoError(t, err)
	_, err = e.Service.SetLevel(ctx, none, channel, models.LevelNone)
	require.NoError(t, err)
	_, err = e.Service.ReplacePreferences(ctx, optedOut, models.Preferences{
		DefaultLevel: models.LevelAll,
		Kinds:        map[models.Kind]bool{models.KindVideoPublished: false},
	})
	require.NoError(t, err)
	_, err = e.Service.ReplacePreferences(ctx, defaultNone, models.Preferences{
		DefaultLevel: models.LevelNone,
	})
	require.NoError(t, err)

	other := &recommendationscontract.Affinity{Id: uuid.NewV7().String(), Weight: 0.9}
	e.Recommendations.Set(cold, &recommendationscontract.ViewerSignals{Cold: true})
	e.Recommendations.Set(warm, &recommendationscontract.ViewerSignals{
		Channels: []*recommendationscontract.Affinity{other},
	})
	e.Recommendations.Set(channelFan, &recommendationscontract.ViewerSignals{
		Channels: []*recommendationscontract.Affinity{{Id: channel.String(), Weight: 0.5}},
	})
	e.Recommendations.Set(categoryFan, &recommendationscontract.ViewerSignals{
		Categories: []*recommendationscontract.Affinity{{Id: category.String(), Weight: 0.5}},
	})

	p := publication(channel, &category)
	publish(t, e, p)
	drain(t, e.Service)

	got := recipients(t, e)
	assert.ElementsMatch(t, []uuid.UUID{all, cold, channelFan, categoryFan, unknown}, got)
	assert.Equal(t, 4, e.Count(t, `select filtered from notification.fanout_jobs`))
}

// An age-restricted upload is not announced to subscribers whose restricted
// mode is on, or whose preference users cannot give; the rest hear about it.
func TestFanoutLeavesOutRestrictedSubscribers(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	open, restricted, unknown := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	e.Engagement.Add(channel, open, restricted, unknown)
	for _, u := range []uuid.UUID{open, restricted, unknown} {
		_, err := e.Service.SetLevel(ctx, u, channel, models.LevelAll)
		require.NoError(t, err)
	}
	e.Users.Restrict(restricted)
	e.Users.NoProfile(unknown)

	video := e.Video.Add(channel, "Flagged")
	e.Video.AgeRestrict(video)
	p := publication(channel, nil)
	p.VideoId = video.String()
	publish(t, e, p)
	drain(t, e.Service)

	assert.ElementsMatch(t, []uuid.UUID{open}, recipients(t, e))
	assert.Equal(t, 2, e.Count(t, `select filtered from notification.fanout_jobs`),
		"the restricted and the profile-less subscriber count as filtered")
	assert.Equal(t, 1, e.Users.PrefsCalls, "one call for the page")
}

// An upload that is not age-restricted asks users nothing.
func TestFanoutOfAnUnrestrictedVideoAsksNobody(t *testing.T) {
	e := nt.New(t)
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	restricted := uuid.NewV7()
	e.Engagement.Add(channel, restricted)
	_, err := e.Service.SetLevel(t.Context(), restricted, channel, models.LevelAll)
	require.NoError(t, err)
	e.Users.Restrict(restricted)

	video := e.Video.Add(channel, "Plain")
	p := publication(channel, nil)
	p.VideoId = video.String()
	publish(t, e, p)
	drain(t, e.Service)

	assert.ElementsMatch(t, []uuid.UUID{restricted}, recipients(t, e))
	assert.Zero(t, e.Users.PrefsCalls)
}

// Restricted mode fails safe in a fan-out by failing the page: the job is
// released and finishes once video and users answer again.
func TestFanoutReleasesTheJobWhenRestrictedModeCannotBeChecked(t *testing.T) {
	for name, fail := range map[string]func(e *nt.Env, err error){
		"video": func(e *nt.Env, err error) { e.Video.SetErr(err) },
		"users": func(e *nt.Env, err error) { e.Users.SetPrefsErr(err) },
	} {
		t.Run(name, func(t *testing.T) {
			e := nt.New(t)
			channel := e.Users.Channel(uuid.NewV7(), "Channel")
			viewer := uuid.NewV7()
			e.Engagement.Add(channel, viewer)
			_, err := e.Service.SetLevel(t.Context(), viewer, channel, models.LevelAll)
			require.NoError(t, err)
			video := e.Video.Add(channel, "Flagged")
			e.Video.AgeRestrict(video)
			p := publication(channel, nil)
			p.VideoId = video.String()
			publish(t, e, p)

			fail(e, nt.Unavailable)
			j, err := e.Service.ClaimJob(t.Context())
			require.NoError(t, err)
			require.Error(t, e.Service.RunJob(t.Context(), j))
			assert.Equal(t, "pending", jobState(t, e, p.GetVideoId()))
			assert.Empty(t, recipients(t, e), "nobody is notified while it cannot be checked")

			fail(e, nil)
			drain(t, e.Service)
			assert.ElementsMatch(t, []uuid.UUID{viewer}, recipients(t, e))
		})
	}
}

func recipients(t *testing.T, e *nt.Env) []uuid.UUID {
	t.Helper()
	rows, err := e.DB.Query(`select recipient_id from notification.notifications`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var out []uuid.UUID
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		out = append(out, uuid.MustParse(raw))
	}

	return out
}

// Without recommendations, or when it fails, personalised degrades to all.
func TestFanoutPersonalisedDegrades(t *testing.T) {
	for name, setup := range map[string]func(e *nt.Env) *services.Service{
		"failing": func(e *nt.Env) *services.Service {
			e.Recommendations.Err = nt.Unavailable
			return e.Service
		},
		"absent": func(e *nt.Env) *services.Service {
			ports := e.Ports()
			ports.Recommendations = nil
			svc, err := services.New(e.DB.DB, ports, e.Config, services.WithClock(e.Clock.Now))
			require.NoError(t, err)
			return svc
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := nt.New(t)
			svc := setup(e)
			channel := e.Users.Channel(uuid.NewV7(), "Channel")
			warm := uuid.NewV7()
			e.Engagement.Add(channel, warm)
			e.Recommendations.Set(warm, &recommendationscontract.ViewerSignals{})

			publish(t, e, publication(channel, nil))
			drain(t, svc)
			assert.Equal(t, []uuid.UUID{warm}, recipients(t, e))
		})
	}
}

// Only a public publication is announced, and a malformed one is dropped.
func TestFanoutOnlyForPublicVideos(t *testing.T) {
	e := nt.New(t)
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	e.Engagement.Subscribe(channel, 3)

	unlisted := publication(channel, nil)
	unlisted.Visibility = videocontract.Visibility_VISIBILITY_UNLISTED
	publish(t, e, unlisted)
	publish(t, e, &videocontract.VideoPublished{VideoId: "nope", ChannelId: channel.String()})
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.fanout_jobs`))

	j, err := e.Service.ClaimJob(t.Context())
	require.NoError(t, err)
	assert.Nil(t, j)
}

// A channel with no subscribers completes on its first, empty page.
func TestFanoutOfAChannelWithoutSubscribers(t *testing.T) {
	e := nt.New(t)
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	p := publication(channel, nil)
	p.OccurredAt = timestamppb.New(e.Clock.Now().Add(-time.Minute))
	publish(t, e, p)
	drain(t, e.Service)

	assert.Equal(t, "completed", jobState(t, e, p.GetVideoId()))
	assert.Empty(t, sentEvents(t, e))
}

// A deleted video takes its notifications and their badge with it, cancels
// its fan-out, and, when the deletion arrives first, stops a later
// publication from fanning out at all.
func TestVideoDeletedCancelsFanout(t *testing.T) {
	e := nt.New(t)
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	e.Engagement.Subscribe(channel, 150)

	p := publication(channel, nil)
	publish(t, e, p)
	j, err := e.Service.ClaimJob(t.Context())
	require.NoError(t, err)
	_, err = e.Service.FanoutPage(t.Context(), j)
	require.NoError(t, err)
	reader := recipients(t, e)[0]
	_, err = e.Service.MarkRead(t.Context(), reader, firstID(t, e, reader))
	require.NoError(t, err)

	deleted := &videocontract.VideoDeleted{VideoId: p.GetVideoId(), ChannelId: channel.String()}
	nt.Apply(t, e, videocontract.SubjectDeleted, deleted, e.Service.OnVideoDeleted)

	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.notifications`))
	assert.Equal(t, 0, e.Count(t, `select coalesce(sum(count), 0) from notification.unread_counts`))
	assert.Equal(t, "cancelled", jobState(t, e, p.GetVideoId()))
	_, err = e.Service.FanoutPage(t.Context(), j)
	require.ErrorIs(t, err, services.ErrLeaseLost)

	// Deleted before it was ever published.
	early := publication(channel, nil)
	nt.Apply(t, e, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: early.GetVideoId()}, e.Service.OnVideoDeleted)
	publish(t, e, early)
	assert.Equal(t, "cancelled", jobState(t, e, early.GetVideoId()))
	next, err := e.Service.ClaimJob(t.Context())
	require.NoError(t, err)
	assert.Nil(t, next)

	nt.Apply(t, e, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: "bad"}, e.Service.OnVideoDeleted)
}

func firstID(t *testing.T, e *nt.Env, user uuid.UUID) uuid.UUID {
	t.Helper()
	items, _, err := e.Service.ListInbox(t.Context(), user, models.InboxFilter{Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, items)

	return items[0].ID
}

// The worker loop picks a job up when nudged, and stops with its context.
func TestRunFanoutWorksJobsUntilCancelled(t *testing.T) {
	e := nt.New(t)
	channel := e.Users.Channel(uuid.NewV7(), "Channel")
	e.Engagement.Subscribe(channel, 120)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		e.Service.RunFanout(ctx)
		close(done)
	}()

	publish(t, e, publication(channel, nil))
	assert.Eventually(t, func() bool {
		return e.Count(t, `select count(*) from notification.notifications`) == 120
	}, 10*time.Second, 20*time.Millisecond)

	// A failing page is logged and the loop carries on.
	e.Engagement.SetErr(nt.Unavailable)
	publish(t, e, publication(channel, nil))
	assert.Eventually(t, func() bool { return e.Engagement.CallCount() > 3 },
		10*time.Second, 20*time.Millisecond)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunFanout did not stop")
	}
}
