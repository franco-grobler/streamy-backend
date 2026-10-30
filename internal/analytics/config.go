package analytics

import (
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the analytics module's configuration, loaded from
// config/analytics.yaml and overridden by STREAMY_ANALYTICS_*. A zero tunable
// takes its default, so tests may pass a partial Config.
type Config struct {
	Server struct {
		// Host is the address to bind to. Empty binds to every interface.
		Host string
		// Port is the TCP port the HTTP server listens on.
		Port uint16
	}

	Database struct {
		Host     string
		Port     uint16
		User     string
		Password string
		Name     string
		// SSLMode maps onto libpq's sslmode parameter.
		SSLMode string `mapstructure:"sslmode"`
	}

	// Transport selects the adapters for the ports analytics consumes: local
	// inside the monolith, remote (gRPC) in micro-services.
	Transport string

	Ingest    Ingest
	Heartbeat Heartbeat
	Rollup    Rollup
	Realtime  Realtime
	Raw       Raw
	Beacons   Beacons
	Reporting Reporting
}

// Ingest tunes the ingest buffer.
type Ingest struct {
	// MaxRows flushes the buffer once this many rows are waiting.
	MaxRows int `mapstructure:"maxrows"`
	// Linger is how long the buffer waits for more after the first event
	// before flushing. Zero flushes as soon as the previous flush is done:
	// group commit, batching only what arrives meanwhile.
	Linger time.Duration
	// Queue is how many submissions may wait for a flush before submitting
	// blocks, which is backpressure on the bus rather than loss.
	Queue int
}

// Heartbeat describes the samples playback sends.
type Heartbeat struct {
	// MaxGap caps the time credited between two samples of a session, so a
	// player that went quiet is not credited the silence.
	MaxGap time.Duration `mapstructure:"maxgap"`
	// Interval is the nominal time between samples, which the realtime
	// window credits per playing sample.
	Interval time.Duration
}

// Rollup tunes the rollup pipeline.
type Rollup struct {
	// Interval is how often dirty windows are looked for.
	Interval time.Duration
	// HourlyEvery and DailyEvery are the least time between two
	// recomputations of the same window, so the current day is not
	// rescanned on every tick.
	HourlyEvery time.Duration `mapstructure:"hourlyevery"`
	DailyEvery  time.Duration `mapstructure:"dailyevery"`
	// Batch bounds the windows one pass claims.
	Batch int
	// Lease is how long a claimed window stays one worker's.
	Lease time.Duration
	// HourlyRetention is how long hourly rollups are kept; older periods are
	// served at day granularity.
	HourlyRetention time.Duration `mapstructure:"hourlyretention"`
	// RetentionBuckets is the fixed number of position buckets in a
	// retention curve.
	RetentionBuckets int `mapstructure:"retentionbuckets"`
	// AttributionWindow is how long before a view a click on a surface
	// still counts as where the view came from.
	AttributionWindow time.Duration `mapstructure:"attributionwindow"`
}

// Realtime tunes the near-real-time window.
type Realtime struct {
	// Window is how far back the window reaches.
	Window time.Duration
	// Bucket is its granularity.
	Bucket time.Duration
}

// Raw tunes the raw event store.
type Raw struct {
	// Retention is how long raw events are kept, by dropping day partitions.
	Retention time.Duration
	// PartitionsAhead is how many future days have a partition ready.
	PartitionsAhead int `mapstructure:"partitionsahead"`
	// Maintenance is how often partitions are created and dropped and the
	// realtime and hourly windows pruned.
	Maintenance time.Duration
}

// Beacons tunes POST /analytics/events.
type Beacons struct {
	// PerMinute is how many beacons one client may report per minute.
	PerMinute int `mapstructure:"perminute"`
	// MaxSkew is how far a beacon's time may be from the server's.
	MaxSkew time.Duration `mapstructure:"maxskew"`
}

// Reporting bounds the reporting endpoints.
type Reporting struct {
	// MaxDays is the longest period one report covers.
	MaxDays int `mapstructure:"maxdays"`
}

// Defaults for the tunables, applied by WithDefaults.
const (
	DefaultIngestMaxRows     = 2000
	DefaultIngestQueue       = 4096
	DefaultHeartbeatMaxGap   = 30 * time.Second
	DefaultHeartbeatInterval = 10 * time.Second
	DefaultRollupInterval    = 30 * time.Second
	DefaultRollupHourlyEvery = time.Minute
	DefaultRollupDailyEvery  = 15 * time.Minute
	DefaultRollupBatch       = 16
	DefaultRollupLease       = 5 * time.Minute
	DefaultHourlyRetention   = 14 * 24 * time.Hour
	DefaultRetentionBuckets  = 100
	DefaultAttributionWindow = 30 * time.Minute
	DefaultRealtimeWindow    = 48 * time.Hour
	DefaultRealtimeBucket    = 5 * time.Minute
	DefaultRawRetention      = 180 * 24 * time.Hour
	DefaultPartitionsAhead   = 3
	DefaultMaintenance       = time.Hour
	DefaultBeaconsPerMinute  = 600
	DefaultBeaconMaxSkew     = 24 * time.Hour
	DefaultReportingMaxDays  = 366
)

// WithDefaults fills every unset tunable.
func (c Config) WithDefaults() Config {
	set := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	setInt := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}

	setInt(&c.Ingest.MaxRows, DefaultIngestMaxRows)
	if c.Ingest.Linger < 0 {
		c.Ingest.Linger = 0
	}
	setInt(&c.Ingest.Queue, DefaultIngestQueue)
	set(&c.Heartbeat.MaxGap, DefaultHeartbeatMaxGap)
	set(&c.Heartbeat.Interval, DefaultHeartbeatInterval)
	set(&c.Rollup.Interval, DefaultRollupInterval)
	set(&c.Rollup.HourlyEvery, DefaultRollupHourlyEvery)
	set(&c.Rollup.DailyEvery, DefaultRollupDailyEvery)
	setInt(&c.Rollup.Batch, DefaultRollupBatch)
	set(&c.Rollup.Lease, DefaultRollupLease)
	set(&c.Rollup.HourlyRetention, DefaultHourlyRetention)
	setInt(&c.Rollup.RetentionBuckets, DefaultRetentionBuckets)
	set(&c.Rollup.AttributionWindow, DefaultAttributionWindow)
	set(&c.Realtime.Window, DefaultRealtimeWindow)
	set(&c.Realtime.Bucket, DefaultRealtimeBucket)
	set(&c.Raw.Retention, DefaultRawRetention)
	setInt(&c.Raw.PartitionsAhead, DefaultPartitionsAhead)
	set(&c.Raw.Maintenance, DefaultMaintenance)
	setInt(&c.Beacons.PerMinute, DefaultBeaconsPerMinute)
	set(&c.Beacons.MaxSkew, DefaultBeaconMaxSkew)
	setInt(&c.Reporting.MaxDays, DefaultReportingMaxDays)

	return c
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the analytics database.
func (c Config) DSN() string {
	return fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		c.Database.Host,
		c.Database.Port,
		c.Database.User,
		c.Database.Password,
		c.Database.Name,
		c.Database.SSLMode,
	)
}

// Load reads config/analytics.yaml, relative to the working directory, with
// STREAMY_ANALYTICS_* overrides, and applies the defaults.
func Load() (Config, error) {
	var c Config
	if err := config.New("analytics").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("analytics: load configuration: %w", err)
	}

	return c.WithDefaults(), nil
}
