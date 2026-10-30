package feed

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadReadsTheConfigFile(t *testing.T) {
	t.Setenv("STREAMY_FEED_HYDRATION_TIMEOUT", "250ms")
	t.Chdir("../..")

	c, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 250*time.Millisecond, c.Hydration.Timeout)
	assert.Equal(t, 30*time.Second, c.Cache.TTL)
	assert.Equal(t, 10*time.Minute, c.Cache.FallbackTTL)
	assert.Equal(t, time.Minute, c.Cache.SweepInterval)
}

func TestDefaultsAndValidate(t *testing.T) {
	c := Config{}
	c.ApplyDefaults()
	require.NoError(t, c.Validate())
	assert.Equal(t, 500*time.Millisecond, c.Hydration.Timeout)

	off := Config{Cache: CacheConfig{TTL: -1}}
	off.ApplyDefaults()
	require.NoError(t, off.Validate(), "a negative TTL disables the fresh cache")

	for name, mutate := range map[string]func(*Config){
		"fallback shorter": func(c *Config) { c.Cache.FallbackTTL = time.Second },
		"no sweep":         func(c *Config) { c.Cache.SweepInterval = -1 },
		"no timeout":       func(c *Config) { c.Hydration.Timeout = -1 },
	} {
		c := Config{}
		c.ApplyDefaults()
		mutate(&c)
		assert.Error(t, c.Validate(), name)
	}
}
