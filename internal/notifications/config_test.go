package notifications_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/notifications"
)

func TestWithDefaults(t *testing.T) {
	c := notifications.Config{}.WithDefaults()

	assert.Equal(t, notifications.DefaultFanoutPageSize, c.Fanout.PageSize)
	assert.Equal(t, notifications.DefaultFanoutWorkers, c.Fanout.Workers)
	assert.Equal(t, notifications.DefaultFanoutLease, c.Fanout.Lease)
	assert.Equal(t, notifications.DefaultFanoutPoll, c.Fanout.Poll)
	assert.Equal(t, notifications.DefaultInboxRetention, c.Inbox.Retention)
	assert.Equal(t, notifications.DefaultInboxPrune, c.Inbox.Prune)
	assert.Equal(t, notifications.DefaultInboxPruneBatch, c.Inbox.PruneBatch)
	assert.Equal(t, notifications.DefaultDeliveryPoll, c.Delivery.Poll)
	assert.Equal(t, notifications.DefaultDeliveryBatch, c.Delivery.Batch)
	assert.Equal(t, notifications.DefaultDeliveryAttempts, c.Delivery.MaxAttempts)

	var set notifications.Config
	set.Fanout.PageSize = 7
	set.Delivery.MaxAttempts = 2
	set = set.WithDefaults()
	assert.Equal(t, 7, set.Fanout.PageSize, "a set value is kept")
	assert.Equal(t, 2, set.Delivery.MaxAttempts)
}

func TestAddressAndDSN(t *testing.T) {
	var c notifications.Config
	c.Server.Port = 8090
	c.Database.Host, c.Database.Port, c.Database.User = "db", 5432, "streamy"
	c.Database.Password, c.Database.Name, c.Database.SSLMode = "pw", "n", "disable"

	assert.Equal(t, ":8090", c.Address())
	assert.Equal(t, "host=db port=5432 user=streamy password=pw dbname=n sslmode=disable", c.DSN())
}

// The committed config/notifications.yaml must load, durations and all, and an
// environment variable must override it.
func TestLoad(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(filepath.Join(wd, "..", ".."))
	t.Setenv("STREAMY_NOTIFICATIONS_FANOUT_PAGESIZE", "250")

	c, err := notifications.Load()
	require.NoError(t, err)

	assert.Equal(t, uint16(8090), c.Server.Port)
	assert.Equal(t, 250, c.Fanout.PageSize)
	assert.Equal(t, 30*time.Second, c.Fanout.Lease)
	assert.Equal(t, 90*24*time.Hour, c.Inbox.Retention)
	assert.Equal(t, 10000, c.Inbox.PruneBatch)
	assert.Equal(t, 5, c.Delivery.MaxAttempts)
	assert.Equal(t, "remote", c.Transport)
}
