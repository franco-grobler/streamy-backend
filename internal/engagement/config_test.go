package engagement

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GetConfig reads ./config/engagement.yaml relative to the working directory,
// which is the repository root when the service runs.
func TestGetConfigReadsTheConfigFile(t *testing.T) {
	t.Setenv("STREAMY_ENGAGEMENT_DATABASE_HOST", "engagement-db.internal")
	t.Setenv("STREAMY_ENGAGEMENT_SERVER_PORT", "9096")
	t.Setenv("STREAMY_ENGAGEMENT_SUBSCRIBERS_PUBLICLISTS", "true")
	t.Chdir("../..")

	config := GetConfig()

	assert.Equal(t, 2160*time.Hour, config.History.Retention)
	assert.Equal(t, 720*time.Hour, config.Dedupe.Retention)
	assert.Equal(t, time.Hour, config.Sweep.Interval)
	assert.Equal(t, 10000, config.Sweep.Batch)
	assert.Equal(t, 15*time.Minute, config.Reconcile.Interval)
	assert.Equal(t, 100, config.Subscribers.DefaultPage)
	assert.Equal(t, 1000, config.Subscribers.MaxPage)

	assert.True(t, config.Subscribers.PublicLists, "overridden by the environment")
	require.Equal(t, ":9096", config.Address())
	assert.Contains(t, config.DSN(), "host=engagement-db.internal")
	assert.Contains(t, config.DSN(), "dbname=streamy_engagement")
}
