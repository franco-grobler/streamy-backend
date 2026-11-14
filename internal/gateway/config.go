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
		// RotateEvery retires the pooled connections to every service this
		// often. Zero never does.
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
