package gateway

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadNamesAnUpstreamForEveryModule(t *testing.T) {
	t.Setenv("STREAMY_GATEWAY_UPSTREAMS_USERS", "http://streamy-users:8080")
	t.Chdir("../..")

	cfg, err := Load()

	require.NoError(t, err)
	assert.Equal(t, "http://streamy-users:8080", cfg.Upstreams["users"])
	assert.Equal(t, "http://video:8080", cfg.Upstreams["video"])
	for _, r := range Routes {
		assert.NotEmpty(t, cfg.Upstreams[r.Module], r.Module)
	}
	assert.Equal(t, ":8080", cfg.Address())
	assert.Equal(t, 256, cfg.Transport.MaxIdleConnsPerHost)
	assert.Equal(t, 5*time.Second, cfg.Transport.DialTimeout)
	assert.Equal(t, 30*time.Second, cfg.Transport.RotateEvery)
}
