// Package monolith holds the configuration of the monolith binary: the
// infrastructure every module shares when they run in one process.
package monolith

import (
	"fmt"
	"net"
	"strconv"

	"github.com/franco-grobler/streamy-backend/pkg/config"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Config is loaded from config/monolith.yaml, overridden by
// STREAMY_MONOLITH_*.
type Config struct {
	Server struct {
		Host string
		Port uint16
	}

	Database struct {
		Host     string
		Port     uint16
		User     string
		Password string
		Name     string
		SSLMode  string `mapstructure:"sslmode"`
		// MaxOpenConns and MaxIdleConns bound the one pool every module
		// shares.
		MaxOpenConns int
		MaxIdleConns int
	}

	Storage struct {
		// Backend is s3 or local.
		Backend string
		S3      struct {
			Endpoint       string
			PublicEndpoint string
			PublicUseSSL   bool
			AccessKey      string
			SecretKey      string
			Bucket         string
			Region         string
			UseSSL         bool
			EnsureBucket   bool
			PublicBucket   string
			PublicBaseURL  string `mapstructure:"publicbaseurl"`
		}
		Local struct {
			Directory string
			BaseURL   string `mapstructure:"baseurl"`
			Secret    string
		}
	}

	Bus struct {
		Workers     int
		Buffer      int
		MaxAttempts int
	}

	// Valkey is the shared fast state modules may use (platform.Deps.Valkey):
	// playback keeps its live sessions there when sessions.store is valkey.
	// An empty address configures none.
	Valkey struct {
		Address  string
		Password string
		DB       int `mapstructure:"db"`
	}
}

// Load reads the configuration.
func Load() (Config, error) {
	var c Config
	if err := config.New("monolith").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("monolith: load configuration: %w", err)
	}

	return c, nil
}

// Address is the host:port the HTTP server listens on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN is the libpq connection string for the shared database.
func (c Config) DSN() string {
	return fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s "+pg.Protocol,
		c.Database.Host,
		c.Database.Port,
		c.Database.User,
		c.Database.Password,
		c.Database.Name,
		c.Database.SSLMode,
	)
}
