package services_test

import (
	"database/sql"
	"errors"
	"testing"
	"uuid"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	nt "github.com/franco-grobler/streamy-backend/internal/notifications/notificationstest"
	"github.com/franco-grobler/streamy-backend/internal/notifications/services"
)

// Every query reports a database it cannot reach rather than answering
// wrongly.
func TestDatabaseFailuresAreReported(t *testing.T) {
	e := nt.New(t)
	db, err := sql.Open("postgres", e.DB.DSN)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	svc, err := services.New(db, e.Ports(), e.Config, services.WithClock(e.Clock.Now))
	require.NoError(t, err)
	ctx := t.Context()
	user, id := uuid.NewV7(), uuid.NewV7()
	channel := e.Users.Channel(uuid.NewV7(), "c")

	_, _, err = svc.ListInbox(ctx, user, models.InboxFilter{})
	assert.Error(t, err)
	_, err = svc.UnreadCount(ctx, user)
	assert.Error(t, err)
	_, err = svc.UnreadCounts(ctx, []uuid.UUID{user})
	assert.Error(t, err)
	_, err = svc.MarkRead(ctx, user, id)
	assert.Error(t, err)
	_, err = svc.MarkAllRead(ctx, user)
	assert.Error(t, err)
	assert.Error(t, svc.Dismiss(ctx, user, id))
	_, err = svc.GetPreferences(ctx, user)
	assert.Error(t, err)
	_, err = svc.ReplacePreferences(ctx, user, models.DefaultPreferences())
	assert.Error(t, err)
	_, err = svc.RegisterDevice(
		ctx,
		user,
		models.NewDevice{Platform: models.PlatformWeb, Token: "x"},
	)
	assert.Error(t, err)
	assert.Error(t, svc.DeregisterDevice(ctx, user, id))
	_, err = svc.SetLevel(ctx, user, channel, models.LevelAll)
	assert.Error(t, err)
	assert.Error(t, svc.ResetLevel(ctx, user, channel))
	_, _, err = svc.GetLevel(ctx, user, channel)
	assert.Error(t, err)
	_, err = svc.ClaimJob(ctx)
	assert.Error(t, err)
	_, err = svc.DeliverPushes(ctx)
	assert.Error(t, err)
	_, err = svc.Prune(ctx)
	assert.Error(t, err)

	e.Engagement.Subscribe(channel, 1)
	_, err = svc.FanoutPage(ctx, &services.Job{ID: id, ChannelID: channel})
	assert.Error(t, err)
}

func TestIsRetryable(t *testing.T) {
	assert.True(t, services.IsRetryable(&pq.Error{Code: "40P01"}))
	assert.True(t, services.IsRetryable(&pq.Error{Code: "40001"}))
	assert.False(t, services.IsRetryable(&pq.Error{Code: "23505"}))
	assert.False(t, services.IsRetryable(errors.New("plain")))
}
