package engagement

import (
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config contains the configuration for the engagement module.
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

	History struct {
		// Retention is the rolling window watch history is kept for.
		Retention time.Duration
	}

	Dedupe struct {
		// Retention is how long a processed event_id, and the tombstones of
		// deleted videos and erased users, are kept. It must outlast the
		// longest redelivery delay and the lifetime of an access token.
		Retention time.Duration
	}

	Sweep struct {
		// Interval is how often expired history and dedupe rows are pruned.
		Interval time.Duration
		// Batch is the most rows one table loses per sweep.
		Batch int
	}

	Reconcile struct {
		// Interval is how often the counters are recomputed from their
		// source rows and the disagreement reported as drift.
		Interval time.Duration
	}

	Subscribers struct {
		// DefaultPage and MaxPage bound a GetSubscriberIDs page.
		DefaultPage int
		MaxPage     int
		// PublicLists publishes every channel's subscriber list on
		// GET /channels/{id}/subscribers. There is no per-channel setting
		// yet, so this is the platform's policy.
		PublicLists bool
	}
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the engagement database.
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

var (
	loaded Config
	once   sync.Once
)

// GetConfig returns the engagement configuration, loaded once from
// config/engagement.yaml and STREAMY_ENGAGEMENT_* overrides.
func GetConfig() Config {
	once.Do(func() {
		if err := config.New("engagement").Unmarshal(&loaded); err != nil {
			Logger.Error("Failed to load engagement configuration", "error", err)
		}
	})

	return loaded
}
