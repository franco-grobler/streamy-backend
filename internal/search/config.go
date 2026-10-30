package search

import (
	"fmt"
	"net"
	"strconv"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the search module's configuration, loaded from
// config/search.yaml and overridden by STREAMY_SEARCH_*. A zero value in
// Pages, Suggest or Reindex takes the default, so tests may pass a partial
// Config.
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

	// Transport selects the adapters for the ports search consumes: local
	// inside the monolith, remote (gRPC) in micro-services.
	Transport string

	// Operators are the public UUIDs of the users allowed the operator
	// endpoints: reindexing and inspecting documents. Tokens carry no role,
	// so the list is configuration.
	Operators []string

	Pages Pages

	Suggest Suggest

	Reindex Reindex
}

// Pages tunes the query endpoint.
type Pages struct {
	// DefaultLimit is the page size when a request names none.
	DefaultLimit int `mapstructure:"defaultlimit"`
}

// Suggest tunes typeahead.
type Suggest struct {
	// DefaultLimit is how many completions are returned when the request
	// names no limit.
	DefaultLimit int `mapstructure:"defaultlimit"`
	// RankTimeout is the deadline on recommendations.RankSuggestions. It is
	// shorter than the endpoint's own budget, so a slow ranking degrades the
	// order rather than the latency.
	RankTimeout time.Duration `mapstructure:"ranktimeout"`
}

// Reindex tunes rebuilds.
type Reindex struct {
	// Batch is how many entities one port call fetches.
	Batch int
	// Interval is the pause between batches, which rate-limits a rebuild so
	// it cannot saturate the modules it reads from.
	Interval time.Duration
	// Poll is how often an idle worker looks for a queued rebuild.
	Poll time.Duration
	// StaleAfter is how long a running rebuild may go without progress
	// before it is presumed dead with its process and marked failed.
	StaleAfter time.Duration `mapstructure:"staleafter"`
}

// Defaults for the tunables, applied by WithDefaults.
const (
	DefaultPageLimit         = 20
	DefaultSuggestLimit      = 10
	DefaultRankTimeout       = 80 * time.Millisecond
	DefaultReindexBatch      = 100
	DefaultReindexInterval   = 200 * time.Millisecond
	DefaultReindexPoll       = 5 * time.Second
	DefaultReindexStaleAfter = 5 * time.Minute
)

// WithDefaults fills every unset tunable.
func (c Config) WithDefaults() Config {
	if c.Pages.DefaultLimit <= 0 {
		c.Pages.DefaultLimit = DefaultPageLimit
	}
	if c.Suggest.DefaultLimit <= 0 {
		c.Suggest.DefaultLimit = DefaultSuggestLimit
	}
	if c.Suggest.RankTimeout <= 0 {
		c.Suggest.RankTimeout = DefaultRankTimeout
	}
	if c.Reindex.Batch <= 0 {
		c.Reindex.Batch = DefaultReindexBatch
	}
	if c.Reindex.Interval <= 0 {
		c.Reindex.Interval = DefaultReindexInterval
	}
	if c.Reindex.Poll <= 0 {
		c.Reindex.Poll = DefaultReindexPoll
	}
	if c.Reindex.StaleAfter <= 0 {
		c.Reindex.StaleAfter = DefaultReindexStaleAfter
	}

	return c
}

// IsOperator reports whether user may use the operator endpoints.
func (c Config) IsOperator(user uuid.UUID) bool {
	for _, op := range c.Operators {
		if id, err := uuid.Parse(op); err == nil && id == user {
			return true
		}
	}

	return false
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the search database.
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

// Load reads config/search.yaml, relative to the working directory, with
// STREAMY_SEARCH_* overrides, and applies the defaults.
func Load() (Config, error) {
	var c Config
	if err := config.New("search").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("search: load configuration: %w", err)
	}

	return c.WithDefaults(), nil
}
