package gateway

import (
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is loaded from config/gateway.yaml, overridden by
// STREAMY_GATEWAY_*.
type Config struct {
	Server struct {
		Host string
		Port uint16
	}

	// Upstreams is where each module's HTTP API is served, by module.
	Upstreams map[string]string

	Transport struct {
		MaxIdleConnsPerHost int
		IdleConnTimeout     time.Duration
		DialTimeout         time.Duration
		// RotateEvery is about how long a connection to a service is kept,
		// give or take a quarter. Each connection that reaches it has the
		// next request to its service retire the connection that request is
		// answered on. Zero keeps connections until they idle out.
		RotateEvery time.Duration
	}
}

// Load reads the configuration.
func Load() (Config, error) {
	var c Config
	if err := config.New("gateway").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("gateway: load configuration: %w", err)
	}

	return c, nil
}

// Address is where the gateway listens.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}
