package cache_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"

	"github.com/franco-grobler/streamy-backend/pkg/cache"
	"github.com/franco-grobler/streamy-backend/pkg/cache/valkeytest"
)

func newCache(t *testing.T) (*cache.ValkeyCache, valkey.Client, string) {
	t.Helper()
	client := valkeytest.New(t, 0)
	prefix := valkeytest.Prefix(t, client)

	return cache.NewValkeyCache(client, prefix), client, prefix
}

func TestGetStringReadsTheKeyItWasSetUnder(t *testing.T) {
	c, client, prefix := newCache(t)
	assert.Equal(t, prefix, c.GetPrefix())

	require.NoError(t, c.Set("greeting", "hello"))
	got, err := c.GetString("greeting")
	require.NoError(t, err, "the key is prefixed once, not twice")
	assert.Equal(t, "hello", got)

	stored, err := client.Do(t.Context(), client.B().Get().Key(prefix+"greeting").Build()).
		ToString()
	require.NoError(t, err)
	assert.Equal(t, "hello", stored)
}

func TestGetRawOfAMissingKeyIsNil(t *testing.T) {
	c, _, _ := newCache(t)

	_, err := c.GetRaw("missing")
	assert.True(t, valkey.IsValkeyNil(err))
	_, err = c.GetString("missing")
	assert.True(t, valkey.IsValkeyNil(err))
}

func TestSetWithOptionsExpires(t *testing.T) {
	c, client, prefix := newCache(t)

	require.NoError(
		t,
		c.SetWithOptions("short", "lived", cache.SetOptions{Timeout: time.Minute}),
	)
	ttl, err := client.Do(t.Context(), client.B().Ttl().Key(prefix+"short").Build()).AsInt64()
	require.NoError(t, err)
	assert.InDelta(t, 60, ttl, 2)
	got, err := c.GetString("short")
	require.NoError(t, err)
	assert.Equal(t, "lived", got)
}
