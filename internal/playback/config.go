package playback

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the playback module's settings, loaded from config/playback.yaml
// and overridden by STREAMY_PLAYBACK_*.
type Config struct {
	// PublicBaseURL is where clients reach this module's API, for the
	// manifest URLs GET /playback/{videoId} hands out.
	PublicBaseURL string `mapstructure:"publicbaseurl"`

	Heartbeat HeartbeatConfig
	Sessions  SessionConfig
	Views     ViewConfig
	Cache     CacheConfig
	Signing   SigningConfig
}

// HeartbeatConfig tunes the firehose.
type HeartbeatConfig struct {
	// IntervalSeconds is how often players are told to report.
	IntervalSeconds int
	// FlushInterval is the batching window: buffered heartbeats, sessions
	// and resume positions are written, and heartbeats published, this
	// often. Shutdown flushes whatever is left.
	FlushInterval time.Duration
	// MaxBatch caps the heartbeats in one published message, and flushes
	// early when the buffer reaches it.
	MaxBatch int
}

// SessionConfig tunes session tracking.
type SessionConfig struct {
	// Timeout closes a session nobody ended once it has been silent this
	// long.
	Timeout time.Duration
	// ResumeInterval is how often a playing session's resume position is
	// written; it is always written when the session ends.
	ResumeInterval time.Duration
	// SweepInterval is how often silent sessions are closed.
	SweepInterval time.Duration
	// Store holds sessions' live state: valkey, shared by every replica, or
	// memory, for tests and a single process without Valkey. Replicas each
	// holding their own memory store credit a session once each.
	Store string
}

// Live session stores.
const (
	StoreMemory = "memory"
	StoreValkey = "valkey"
)

// ViewConfig is the platform's one definition of a view.
type ViewConfig struct {
	// ThresholdSeconds of actual playback make a view, or the whole video
	// when it is shorter.
	ThresholdSeconds float64
	// DedupeWindow collapses repeated views by one viewer of one video.
	DedupeWindow time.Duration
}

// CacheConfig bounds the rendition, manifest and metadata caches. The
// access decision is never cached.
type CacheConfig struct {
	// TTL bounds staleness where an invalidating event does not reach this
	// replica: each event is delivered to one replica of the group.
	TTL        time.Duration `mapstructure:"ttl"`
	MaxEntries int
}

// SigningConfig sets how long signed segment URLs last. A VOD playlist is
// fetched once, so its URLs must outlive the video's own duration; they are
// signed for the duration plus TTL, capped at MaxTTL.
type SigningConfig struct {
	TTL    time.Duration `mapstructure:"ttl"`
	MaxTTL time.Duration `mapstructure:"maxttl"`
}

// Load reads the configuration from config/playback.yaml.
func Load() (Config, error) {
	var c Config
	if err := config.New("playback").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("playback: load configuration: %w", err)
	}

	c.ApplyDefaults()

	return c, c.Validate()
}

// ApplyDefaults fills settings left unset.
func (c *Config) ApplyDefaults() {
	c.PublicBaseURL = strings.TrimSuffix(c.PublicBaseURL, "/")
	setDefault(&c.Heartbeat.IntervalSeconds, 10)
	setDefault(&c.Heartbeat.FlushInterval, time.Second)
	setDefault(&c.Heartbeat.MaxBatch, 500)
	setDefault(&c.Sessions.Timeout, 2*time.Minute)
	setDefault(&c.Sessions.ResumeInterval, 30*time.Second)
	setDefault(&c.Sessions.SweepInterval, 30*time.Second)
	setDefault(&c.Sessions.Store, StoreMemory)
	setDefault(&c.Views.ThresholdSeconds, 30)
	setDefault(&c.Views.DedupeWindow, 30*time.Minute)
	setDefault(&c.Cache.TTL, time.Minute)
	setDefault(&c.Cache.MaxEntries, 10_000)
	setDefault(&c.Signing.TTL, 2*time.Minute)
	setDefault(&c.Signing.MaxTTL, 6*time.Hour)
}

// Validate reports settings the module cannot run with.
func (c Config) Validate() error {
	var errs []error
	if c.Heartbeat.MaxBatch <= 0 || c.Heartbeat.FlushInterval <= 0 {
		errs = append(errs, errors.New("heartbeat batching needs a window and a size"))
	}
	if c.Sessions.Timeout <= time.Duration(c.Heartbeat.IntervalSeconds)*time.Second {
		errs = append(errs, errors.New("sessions.timeout must exceed the heartbeat interval"))
	}
	if c.Sessions.Store != StoreMemory && c.Sessions.Store != StoreValkey {
		errs = append(
			errs,
			fmt.Errorf("sessions.store %q must be memory or valkey", c.Sessions.Store),
		)
	}
	if c.Signing.MaxTTL < c.Signing.TTL {
		errs = append(errs, errors.New("signing.maxTtl must be at least signing.ttl"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("playback: invalid configuration: %w", err)
	}

	return nil
}

// LiveTTL is how long a session's live state outlives its last change: the
// timeout, after which a sweep ends it, plus one sweep interval for that
// sweep to come round, plus half a minute for the flush that writes it.
func (c Config) LiveTTL() time.Duration {
	return c.Sessions.Timeout + c.Sessions.SweepInterval + 30*time.Second
}

// URLTTL is how long the signed URLs for a video of the given length last.
func (c Config) URLTTL(durationSeconds float64) time.Duration {
	ttl := c.Signing.TTL + time.Duration(durationSeconds*float64(time.Second))

	return min(ttl, c.Signing.MaxTTL)
}

func setDefault[T comparable](dst *T, value T) {
	var zero T
	if *dst == zero {
		*dst = value
	}
}
