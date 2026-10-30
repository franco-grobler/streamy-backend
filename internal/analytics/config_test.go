package analytics_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
)

func TestWithDefaults(t *testing.T) {
	c := analytics.Config{}.WithDefaults()

	assert.Equal(t, analytics.DefaultIngestMaxRows, c.Ingest.MaxRows)
	assert.Equal(t, time.Duration(0), c.Ingest.Linger, "zero linger is group commit")
	assert.Equal(t, analytics.DefaultIngestQueue, c.Ingest.Queue)
	assert.Equal(t, analytics.DefaultHeartbeatMaxGap, c.Heartbeat.MaxGap)
	assert.Equal(t, analytics.DefaultHeartbeatInterval, c.Heartbeat.Interval)
	assert.Equal(t, analytics.DefaultRollupInterval, c.Rollup.Interval)
	assert.Equal(t, analytics.DefaultRollupHourlyEvery, c.Rollup.HourlyEvery)
	assert.Equal(t, analytics.DefaultRollupDailyEvery, c.Rollup.DailyEvery)
	assert.Equal(t, analytics.DefaultRollupBatch, c.Rollup.Batch)
	assert.Equal(t, analytics.DefaultRollupLease, c.Rollup.Lease)
	assert.Equal(t, analytics.DefaultHourlyRetention, c.Rollup.HourlyRetention)
	assert.Equal(t, analytics.DefaultRetentionBuckets, c.Rollup.RetentionBuckets)
	assert.Equal(t, analytics.DefaultAttributionWindow, c.Rollup.AttributionWindow)
	assert.Equal(t, analytics.DefaultRealtimeWindow, c.Realtime.Window)
	assert.Equal(t, analytics.DefaultRealtimeBucket, c.Realtime.Bucket)
	assert.Equal(t, analytics.DefaultRawRetention, c.Raw.Retention)
	assert.Equal(t, analytics.DefaultPartitionsAhead, c.Raw.PartitionsAhead)
	assert.Equal(t, analytics.DefaultMaintenance, c.Raw.Maintenance)
	assert.Equal(t, analytics.DefaultBeaconsPerMinute, c.Beacons.PerMinute)
	assert.Equal(t, analytics.DefaultBeaconMaxSkew, c.Beacons.MaxSkew)
	assert.Equal(t, analytics.DefaultReportingMaxDays, c.Reporting.MaxDays)

	var set analytics.Config
	set.Ingest.MaxRows = 7
	set.Ingest.Linger = -time.Second
	set = set.WithDefaults()
	assert.Equal(t, 7, set.Ingest.MaxRows, "a set value is kept")
	assert.Equal(t, time.Duration(0), set.Ingest.Linger)
}

func TestAddressAndDSN(t *testing.T) {
	var c analytics.Config
	c.Server.Port = 8091
	c.Database.Host, c.Database.Port, c.Database.User = "db", 5432, "streamy"
	c.Database.Password, c.Database.Name, c.Database.SSLMode = "pw", "a", "disable"

	assert.Equal(t, ":8091", c.Address())
	assert.Equal(t, "host=db port=5432 user=streamy password=pw dbname=a sslmode=disable", c.DSN())
}

// The committed config/analytics.yaml must load, durations and all, and an
// environment variable must override it.
func TestLoad(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(filepath.Join(wd, "..", ".."))
	t.Setenv("STREAMY_ANALYTICS_INGEST_MAXROWS", "250")

	c, err := analytics.Load()
	require.NoError(t, err)

	assert.Equal(t, uint16(8091), c.Server.Port)
	assert.Equal(t, 250, c.Ingest.MaxRows)
	assert.Equal(t, 5*time.Millisecond, c.Ingest.Linger)
	assert.Equal(t, 48*time.Hour, c.Realtime.Window)
	assert.Equal(t, 14*24*time.Hour, c.Rollup.HourlyRetention)
	assert.Equal(t, 30*time.Minute, c.Rollup.AttributionWindow)
	assert.Equal(t, 100, c.Rollup.RetentionBuckets)
	assert.Equal(t, 180*24*time.Hour, c.Raw.Retention)
	assert.Equal(t, 600, c.Beacons.PerMinute)
	assert.Equal(t, "remote", c.Transport)
}
