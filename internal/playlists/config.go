package playlists

import (
	"fmt"
	"net"
	"strconv"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the playlists module's configuration, loaded from
// config/playlists.yaml and overridden by STREAMY_PLAYLISTS_*. A zero value in
// Pages or Ordering takes the default, so tests may pass a partial Config.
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

	// Transport selects the adapters for the ports playlists consumes: local
	// inside the monolith, remote (gRPC) in micro-services.
	Transport string

	Pages Pages

	Ordering Ordering
}

// Pages tunes pagination.
type Pages struct {
	// DefaultLimit is the page size when a request names none.
	DefaultLimit int `mapstructure:"defaultlimit"`
}

// Ordering tunes the sparse item positions.
type Ordering struct {
	// MaxScale is how many fractional digits a position may carry. A move
	// that would need more rebalances the playlist first, renumbering its
	// items to whole numbers.
	MaxScale int `mapstructure:"maxscale"`
}

// Defaults for the tunables, applied by WithDefaults.
const (
	DefaultPageLimit = 30
	DefaultMaxScale  = 32
)

// WithDefaults fills every unset tunable.
func (c Config) WithDefaults() Config {
	if c.Pages.DefaultLimit <= 0 {
		c.Pages.DefaultLimit = DefaultPageLimit
	}
	if c.Ordering.MaxScale <= 0 {
		c.Ordering.MaxScale = DefaultMaxScale
	}

	return c
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the playlists database.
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

// Load reads config/playlists.yaml, relative to the working directory, with
// STREAMY_PLAYLISTS_* overrides, and applies the defaults.
func Load() (Config, error) {
	var c Config
	if err := config.New("playlists").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("playlists: load configuration: %w", err)
	}

	return c.WithDefaults(), nil
}
