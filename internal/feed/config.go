package feed

import (
	"errors"
	"fmt"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the feed module's settings, loaded from config/feed.yaml and
// overridden by STREAMY_FEED_*.
type Config struct {
	Cache     CacheConfig
	Hydration HydrationConfig
}

// CacheConfig shapes FeedCache, the module's only table.
type CacheConfig struct {
	// TTL is how long an anonymous page is served from the cache without
	// asking recommendations again. Personalised pages are never served
	// fresh from it: a viewer who presses "not interested" or resets their
	// model expects the next page to reflect it. Zero disables the cache on
	// the normal path.
	TTL time.Duration `mapstructure:"ttl"`
	// FallbackTTL is how long any page is kept to stand in for a ranking
	// that cannot be had: the page served while recommendations is down.
	FallbackTTL time.Duration `mapstructure:"fallbackttl"`
	// SweepInterval is how often pages past FallbackTTL are deleted.
	SweepInterval time.Duration
}

// HydrationConfig bounds the fan-out.
type HydrationConfig struct {
	// Timeout caps each hydration call, so a slow provider costs a page its
	// data rather than its latency budget. Visibility is held to it too.
	Timeout time.Duration
}

// Load reads the configuration from config/feed.yaml.
func Load() (Config, error) {
	var c Config
	if err := config.New("feed").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("feed: load configuration: %w", err)
	}

	c.ApplyDefaults()

	return c, c.Validate()
}

// ApplyDefaults fills settings left unset. A negative TTL disables serving
// anonymous pages from the cache.
func (c *Config) ApplyDefaults() {
	setDefault(&c.Cache.TTL, 30*time.Second)
	setDefault(&c.Cache.FallbackTTL, 10*time.Minute)
	setDefault(&c.Cache.SweepInterval, time.Minute)
	setDefault(&c.Hydration.Timeout, 500*time.Millisecond)
}

// Validate reports settings the module cannot run with.
func (c Config) Validate() error {
	var errs []error
	if c.Cache.FallbackTTL < c.Cache.TTL {
		errs = append(errs, errors.New("cache.fallbackTtl must be at least cache.ttl"))
	}
	if c.Cache.SweepInterval <= 0 || c.Hydration.Timeout <= 0 {
		errs = append(
			errs,
			errors.New("cache.sweepInterval and hydration.timeout must be positive"),
		)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("feed: invalid configuration: %w", err)
	}

	return nil
}

func setDefault[T comparable](dst *T, value T) {
	var zero T
	if *dst == zero {
		*dst = value
	}
}
