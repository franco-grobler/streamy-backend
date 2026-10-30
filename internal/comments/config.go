package comments

import (
	"fmt"
	"net"
	"strconv"
	"sync"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config contains the configuration for the comments module.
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

	Moderation struct {
		// SuspectedPatterns are what makes a comment look like spam to a
		// channel that holds suspected comments: any of them appearing in
		// the text, ignoring case.
		SuspectedPatterns []string
	}
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the comments database.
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

// GetConfig returns the comments configuration, loaded once from
// config/comments.yaml and STREAMY_COMMENTS_* overrides.
func GetConfig() Config {
	once.Do(func() {
		if err := config.New("comments").Unmarshal(&loaded); err != nil {
			Logger.Error("Failed to load comments configuration", "error", err)
		}
	})

	return loaded
}
