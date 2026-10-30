package users

import (
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config contains the configuration for the users module.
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

	Registration struct {
		// OrphanGrace is how long a credential left without a profile is
		// kept for its owner to reconnect to before the sweep deletes it.
		OrphanGrace time.Duration
	}

	Cleanup struct {
		// Interval is how often the credential cleanup sweep runs.
		Interval time.Duration
		// Batch is how many cleanups one sweep attempts.
		Batch int
	}

	Handles struct {
		// ReleaseRetention is how long a released handle is held.
		ReleaseRetention time.Duration
		// Reserved handles can never be claimed.
		Reserved []string
	}

	Branding struct {
		// UploadTTL is how long a pre-signed branding upload URL is valid
		// for. Zero takes the handler's default.
		UploadTTL time.Duration `mapstructure:"uploadttl"`
	}

	Preferences struct {
		// The defaults of a viewer who has never saved preferences.
		Language       string
		Region         string
		RestrictedMode bool
		Autoplay       bool
	}
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the users database.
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

// GetConfig returns the users configuration, loaded once from
// config/users.yaml and STREAMY_USERS_* overrides.
func GetConfig() Config {
	once.Do(func() {
		if err := config.New("users").Unmarshal(&loaded); err != nil {
			Logger.Error("Failed to load users configuration", "error", err)
		}
	})

	return loaded
}
