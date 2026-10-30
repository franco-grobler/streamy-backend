package playback

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadReadsTheConfigFile(t *testing.T) {
	t.Setenv("STREAMY_PLAYBACK_HEARTBEAT_MAXBATCH", "50")
	t.Chdir("../..")

	c, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "http://localhost:8080", c.PublicBaseURL)
	assert.Equal(t, 50, c.Heartbeat.MaxBatch)
	assert.Equal(t, time.Second, c.Heartbeat.FlushInterval)
	assert.Equal(t, 10, c.Heartbeat.IntervalSeconds)
	assert.InDelta(t, 30, c.Views.ThresholdSeconds, 0)
	assert.Equal(t, 30*time.Minute, c.Views.DedupeWindow)
	assert.Equal(t, time.Minute, c.Cache.TTL)
	assert.Equal(t, 6*time.Hour, c.Signing.MaxTTL)
	assert.Equal(t, StoreMemory, c.Sessions.Store, "one process needs no Valkey")
}

func TestTheSessionStoreIsChosenByConfiguration(t *testing.T) {
	t.Setenv("STREAMY_PLAYBACK_SESSIONS_STORE", "valkey")
	t.Chdir("../..")

	c, err := Load()
	require.NoError(t, err)
	assert.Equal(t, StoreValkey, c.Sessions.Store)
}

func TestLiveTTLOutlivesTheSweep(t *testing.T) {
	c := Config{}
	c.ApplyDefaults()
	assert.Equal(t, 3*time.Minute, c.LiveTTL(), "2m timeout, a 30s sweep, 30s for the flush")
	assert.Greater(t, c.LiveTTL(), c.Sessions.Timeout+c.Sessions.SweepInterval)
}

func TestURLTTL(t *testing.T) {
	c := Config{}
	c.ApplyDefaults()
	assert.Equal(t, 2*time.Minute+10*time.Second, c.URLTTL(10))
	assert.Equal(t, 6*time.Hour, c.URLTTL(24*3600), "capped")
}

func TestValidate(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"no window":         func(c *Config) { c.Heartbeat.FlushInterval = -1 },
		"timeout too short": func(c *Config) { c.Sessions.Timeout = time.Second },
		"ttl past max":      func(c *Config) { c.Signing.MaxTTL = time.Second },
		"unknown store":     func(c *Config) { c.Sessions.Store = "redis" },
	} {
		c := Config{}
		c.ApplyDefaults()
		mutate(&c)
		assert.Error(t, c.Validate(), name)
	}
}
