package cache

import (
	"context"

	"github.com/valkey-io/valkey-go"
)

// Ensure ValkeyCache implements Cache interface.
var _ Cache[valkey.ValkeyResult] = (*ValkeyCache)(nil)

// ValkeyCache provides a caching implementation using Valkey.
type ValkeyCache struct {
	client valkey.Client
	prefix string
}

// NewValkeyCache creates a new Valkey cache instance.
func NewValkeyCache(client valkey.Client, prefix string) *ValkeyCache {
	return &ValkeyCache{
		client: client,
		prefix: prefix,
	}
}

func (v *ValkeyCache) do(cmd valkey.Completed) valkey.ValkeyResult {
	ctx := context.Background()
	return v.client.Do(ctx, cmd)
}

func (v *ValkeyCache) prefixedKey(key string) string {
	return v.prefix + key
}

// GetPrefix implements Cache.
func (v *ValkeyCache) GetPrefix() string {
	return v.prefix
}

// GetRaw implements Cache.
func (v *ValkeyCache) GetRaw(key string) (valkey.ValkeyResult, error) {
	result := v.do(v.client.B().Get().Key(v.prefixedKey(key)).Build())
	return result, result.Error()
}

// GetString implements Cache.
func (v *ValkeyCache) GetString(key string) (string, error) {
	result, err := v.GetRaw(key)
	if err != nil {
		return "", err
	}

	return result.ToString()
}

// Set implements Cache.
func (v *ValkeyCache) Set(key string, value string) error {
	return v.do(v.client.B().Set().Key(v.prefixedKey(key)).Value(value).Build()).Error()
}

// SetWithOptions implements Cache.
func (v *ValkeyCache) SetWithOptions(key string, value string, options SetOptions) error {
	if err := v.Set(key, value); err != nil {
		return err
	}
	return v.do(
		v.client.B().
			Expire().
			Key(v.prefixedKey(key)).
			Seconds(int64(options.Timeout.Seconds())).
			Build(),
	).Error()
}
