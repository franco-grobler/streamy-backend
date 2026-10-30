package services_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	nt "github.com/franco-grobler/streamy-backend/internal/notifications/notificationstest"
	"github.com/franco-grobler/streamy-backend/internal/notifications/services"
)

// pusher records pushes and answers with err.
type pusher struct {
	mu     sync.Mutex
	pushes []services.Push
	err    error
}

func (p *pusher) Push(_ context.Context, push services.Push) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pushes = append(p.pushes, push)

	return p.err
}

func (p *pusher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pushes)
}

func attemptState(t *testing.T, e *nt.Env) (string, int) {
	t.Helper()
	var (
		state    string
		attempts int
	)
	require.NoError(t, e.DB.QueryRow(
		`select state, attempts from notification.delivery_attempts`).Scan(&state, &attempts))

	return state, attempts
}

// A notification is queued for each of the recipient's devices in the
// transaction that writes it, and sent by the queue worker.
func TestPushIsQueuedAndSent(t *testing.T) {
	p := &pusher{}
	e := nt.New(t, services.WithPusher(p))
	ctx := t.Context()
	user := uuid.NewV7()
	d, err := e.Service.RegisterDevice(ctx, user,
		models.NewDevice{Platform: models.PlatformIOS, Token: "a"})
	require.NoError(t, err)
	_, err = e.Service.RegisterDevice(ctx, user,
		models.NewDevice{Platform: models.PlatformWeb, Token: "b"})
	require.NoError(t, err)
	_, err = e.Service.RegisterDevice(ctx, uuid.NewV7(),
		models.NewDevice{Platform: models.PlatformWeb, Token: "c"})
	require.NoError(t, err)

	seed(t, e, user, 1)
	assert.Equal(t, 2, e.Count(t, `select count(*) from notification.delivery_attempts`))

	n, err := e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	require.Equal(t, 2, p.count())
	assert.Equal(t, models.KindNewSubscriber, p.pushes[0].Notification.Kind)
	assert.Equal(t, user, p.pushes[0].Notification.RecipientID)
	assert.Equal(t, 2, e.Count(t, `select count(*) from notification.delivery_attempts
		where state = 'sent' and attempts = 1`))
	assert.Equal(t, 1, e.Count(t, `select count(*) from notification.devices
		where id = $1 and last_delivery_at is not null`, d.ID))

	n, err = e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n, "nothing is sent twice")
}

// A user who turned push off has nothing queued.
func TestPushOffQueuesNothing(t *testing.T) {
	e := nt.New(t)
	ctx := t.Context()
	user := uuid.NewV7()
	_, err := e.Service.RegisterDevice(ctx, user,
		models.NewDevice{Platform: models.PlatformIOS, Token: "a"})
	require.NoError(t, err)
	_, err = e.Service.ReplacePreferences(ctx, user,
		models.Preferences{DefaultLevel: models.LevelAll, Push: false})
	require.NoError(t, err)

	seed(t, e, user, 1)
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.delivery_attempts`))
}

// A failing provider is retried with backoff until the attempts run out,
// counted by cause, without touching the inbox.
func TestPushFailuresRetryThenGiveUp(t *testing.T) {
	p := &pusher{err: &services.PushError{Cause: "unavailable", Err: errors.New("503")}}
	e := nt.New(t, services.WithPusher(p))
	ctx := t.Context()
	user := uuid.NewV7()
	_, err := e.Service.RegisterDevice(ctx, user,
		models.NewDevice{Platform: models.PlatformIOS, Token: "a"})
	require.NoError(t, err)
	seed(t, e, user, 1)

	_, err = e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	state, attempts := attemptState(t, e)
	assert.Equal(t, "queued", state)
	assert.Equal(t, 1, attempts)

	n, err := e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, n, "not due until the backoff passes")

	for range e.Config.Delivery.MaxAttempts {
		e.Clock.Advance(time.Hour)
		_, err = e.Service.DeliverPushes(ctx)
		require.NoError(t, err)
	}
	state, attempts = attemptState(t, e)
	assert.Equal(t, "failed", state)
	assert.Equal(t, e.Config.Delivery.MaxAttempts, attempts)
	assert.Len(t, inbox(t, e, user), 1, "the inbox is untouched")

	// A plain error is a failure too, with a generic cause.
	p.err = errors.New("boom")
	seed(t, e, user, 1)
	_, err = e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, e.Count(t, `select count(*) from notification.delivery_attempts
		where state = 'queued' and attempts = 1 and last_error = 'boom'`))
}

// A permanent failure is not retried, and an unregistered token removes
// the device.
func TestPushPermanentFailures(t *testing.T) {
	p := &pusher{err: &services.PushError{Cause: "rejected", Permanent: true, Err: errors.New("x")}}
	e := nt.New(t, services.WithPusher(p))
	ctx := t.Context()
	user := uuid.NewV7()
	_, err := e.Service.RegisterDevice(ctx, user,
		models.NewDevice{Platform: models.PlatformIOS, Token: "a"})
	require.NoError(t, err)
	seed(t, e, user, 1)

	_, err = e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	state, _ := attemptState(t, e)
	assert.Equal(t, "failed", state)

	p.err = &services.PushError{Cause: services.CauseUnregistered, Err: errors.New("gone")}
	assert.Contains(t, p.err.Error(), "unregistered")
	assert.Equal(t, "gone", errors.Unwrap(p.err).Error())
	seed(t, e, user, 1)
	_, err = e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.devices`))
}

// A push in quiet hours waits for them to end; one whose notification was
// dismissed meanwhile is dropped.
func TestPushQuietHoursAndDismissed(t *testing.T) {
	p := &pusher{}
	e := nt.New(t, services.WithPusher(p))
	ctx := t.Context()
	user := uuid.NewV7()
	_, err := e.Service.RegisterDevice(ctx, user,
		models.NewDevice{Platform: models.PlatformIOS, Token: "a"})
	require.NoError(t, err)
	// The clock is 12:00 UTC.
	_, err = e.Service.ReplacePreferences(ctx, user, models.Preferences{
		DefaultLevel: models.LevelAll, Push: true,
		QuietHoursStart: "11:00", QuietHoursEnd: "13:30", TimeZone: "UTC",
	})
	require.NoError(t, err)
	seed(t, e, user, 2)

	_, err = e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, p.count())
	assert.Equal(t, 2, e.Count(t, `select count(*) from notification.delivery_attempts
		where state = 'queued' and next_attempt_at = $1`,
		time.Date(2026, time.October, 28, 13, 30, 0, 0, time.UTC)))

	require.NoError(t, e.Service.Dismiss(ctx, user, inbox(t, e, user)[0].ID))
	// Pushes for a notification removed by another path stay until sent.
	e.Exec(t, `delete from notification.notifications`)

	e.Clock.Advance(2 * time.Hour)
	n, err := e.Service.DeliverPushes(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 0, p.count(), "the notification is gone")
	assert.Equal(t, 0, e.Count(t, `select count(*) from notification.delivery_attempts`))
}

func TestQuietUntil(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, time.UTC) }
	prefs := func(start, end, tz string) models.Preferences {
		return models.Preferences{QuietHoursStart: start, QuietHoursEnd: end, TimeZone: tz}
	}

	for name, tc := range map[string]struct {
		prefs models.Preferences
		now   time.Time
		quiet bool
		until time.Time
	}{
		"unset":               {prefs("", "", ""), at(3, 0), false, time.Time{}},
		"same day inside":     {prefs("09:00", "17:00", ""), at(12, 0), true, at(17, 0)},
		"same day outside":    {prefs("09:00", "17:00", ""), at(18, 0), false, time.Time{}},
		"overnight late":      {prefs("22:00", "07:00", ""), at(23, 0), true, at(7, 0).AddDate(0, 0, 1)},
		"overnight early":     {prefs("22:00", "07:00", ""), at(6, 59), true, at(7, 0)},
		"overnight daytime":   {prefs("22:00", "07:00", ""), at(12, 0), false, time.Time{}},
		"zero length":         {prefs("10:00", "10:00", ""), at(10, 0), false, time.Time{}},
		"bad zone":            {prefs("00:00", "23:59", "Mars/Olympus"), at(12, 0), false, time.Time{}},
		"bad time":            {prefs("9am", "17:00", ""), at(12, 0), false, time.Time{}},
		"in a zone two ahead": {prefs("13:00", "15:00", "Africa/Johannesburg"), at(11, 30), true, at(13, 0)},
	} {
		t.Run(name, func(t *testing.T) {
			until, quiet := services.QuietUntil(tc.prefs, tc.now)
			assert.Equal(t, tc.quiet, quiet)
			assert.True(t, tc.until.Equal(until), "until %v, want %v", until, tc.until)
		})
	}
}
