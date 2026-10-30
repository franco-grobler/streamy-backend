package auth

import (
	"fmt"
	"net"
	"strconv"
	"sync"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config contains the configuration for the auth module.
type Config struct {
	Jwt struct {
		Issuer  string
		Secrets struct {
			// Directory is the directory where the JWT keys are stored.
			Directory string
		}
		Lifetime struct {
			// Access is the lifetime of access tokens in seconds.
			Access uint16
			// Refresh is the lifetime of refresh tokens in seconds.
			Refresh uint16
		}
	}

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

	Hasher struct {
		// Memory is the Argon2id memory cost in KiB.
		Memory      uint32
		Iterations  uint32
		Parallelism uint8
		SaltLength  uint32
		KeyLength   uint32
		// MaxConcurrent bounds the hashes and comparisons running at once,
		// so a burst of logins cannot exhaust memory; see hashers.Limit.
		// Zero means unbounded.
		MaxConcurrent int
	}
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the auth database.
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

// GetConfig get a single instance of the auth configuration.
func GetConfig() Config {
	once.Do(func() {
		authConfigInstance := config.New("auth")
		err := authConfigInstance.Unmarshal(&loaded)
		if err != nil {
			Logger.Error("Failed to load auth configuration", "error", err)
		}
	})

	return loaded
}
