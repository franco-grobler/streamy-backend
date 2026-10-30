package cache

import "time"

// SetOptions tunes a single Set.
type SetOptions struct {
	Timeout time.Duration
}

// Cache provides a generic caching interface, allowing for different
// caching implementations.
type Cache[T any] interface {
	// GetPrefix retrieves a common prefix for all keys in this cache.
	GetPrefix() string
	// GetRaw retrieves the raw cached value associated with the given key.
	GetRaw(key string) (T, error)
	// GetString retrieves the cached value as a string associated with the given key.
	GetString(key string) (string, error)
	// SetWithOptions sets a value in the cache with specific options.
	SetWithOptions(key string, value string, options SetOptions) error
	// Set sets a value in the cache with default options.
	Set(key string, value string) error
}
