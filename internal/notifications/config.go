package notifications

import (
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the notifications module's configuration, loaded from
// config/notifications.yaml and overridden by STREAMY_NOTIFICATIONS_*. A zero
// tunable takes its default, so tests may pass a partial Config.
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

	// Transport selects the adapters for the ports notifications consumes:
	// local inside the monolith, remote (gRPC) in micro-services.
	Transport string

	Fanout Fanout
	Inbox  Inbox

	Delivery Delivery
}

// Fanout tunes the leased fan-out workers.
type Fanout struct {
	// PageSize is the limit asked of GetSubscriberIDs, and so the size of
	// one batched inbox write.
	PageSize int `mapstructure:"pagesize"`
	// Workers is how many jobs one instance fans out at once.
	Workers int
	// Lease is how long a claimed job stays a worker's without progress. A
	// worker that dies loses its job after this long.
	Lease time.Duration
	// Poll is how often an idle worker looks for a job.
	Poll time.Duration
}

// Inbox tunes the inbox's rolling retention.
type Inbox struct {
	// Retention is how long a notification is kept. The inbox is the largest
	// table in the platform, so this is a capacity decision.
	Retention time.Duration
	// Prune is how often expired notifications are deleted.
	Prune time.Duration
	// PruneBatch bounds the rows one prune deletes.
	PruneBatch int `mapstructure:"prunebatch"`
}

// Delivery tunes the push queue.
type Delivery struct {
	// Poll is how often the queue is drained.
	Poll time.Duration
	// Batch bounds the attempts one drain claims.
	Batch int
	// MaxAttempts is how often a push is tried before it is given up.
	MaxAttempts int `mapstructure:"maxattempts"`
}

// Defaults for the tunables, applied by WithDefaults.
const (
	DefaultFanoutPageSize   = 1000
	DefaultFanoutWorkers    = 2
	DefaultFanoutLease      = 30 * time.Second
	DefaultFanoutPoll       = time.Second
	DefaultInboxRetention   = 90 * 24 * time.Hour
	DefaultInboxPrune       = time.Hour
	DefaultInboxPruneBatch  = 10000
	DefaultDeliveryPoll     = 2 * time.Second
	DefaultDeliveryBatch    = 100
	DefaultDeliveryAttempts = 5
)

// WithDefaults fills every unset tunable.
func (c Config) WithDefaults() Config {
	if c.Fanout.PageSize <= 0 {
		c.Fanout.PageSize = DefaultFanoutPageSize
	}
	if c.Fanout.Workers <= 0 {
		c.Fanout.Workers = DefaultFanoutWorkers
	}
	if c.Fanout.Lease <= 0 {
		c.Fanout.Lease = DefaultFanoutLease
	}
	if c.Fanout.Poll <= 0 {
		c.Fanout.Poll = DefaultFanoutPoll
	}
	if c.Inbox.Retention <= 0 {
		c.Inbox.Retention = DefaultInboxRetention
	}
	if c.Inbox.Prune <= 0 {
		c.Inbox.Prune = DefaultInboxPrune
	}
	if c.Inbox.PruneBatch <= 0 {
		c.Inbox.PruneBatch = DefaultInboxPruneBatch
	}
	if c.Delivery.Poll <= 0 {
		c.Delivery.Poll = DefaultDeliveryPoll
	}
	if c.Delivery.Batch <= 0 {
		c.Delivery.Batch = DefaultDeliveryBatch
	}
	if c.Delivery.MaxAttempts <= 0 {
		c.Delivery.MaxAttempts = DefaultDeliveryAttempts
	}

	return c
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the notifications database.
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

// Load reads config/notifications.yaml, relative to the working directory,
// with STREAMY_NOTIFICATIONS_* overrides, and applies the defaults.
func Load() (Config, error) {
	var c Config
	if err := config.New("notifications").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("notifications: load configuration: %w", err)
	}

	return c.WithDefaults(), nil
}
