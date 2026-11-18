package service

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Modules is the catalogue: every module that runs as a service.
var Modules = []string{
	"auth", "users", "video", "transcode", "playback", "engagement", "comments",
	"playlists", "search", "feed", "notifications", "analytics", "recommendations",
}

// Config is what one module needs to run as a service of its own, loaded
// from config/service.yaml and overridden by STREAMY_SERVICE_*. The module's
// own settings stay in config/<module>.yaml.
type Config struct {
	Server struct {
		Host string
		Port uint16
	}

	GRPC struct {
		Port                  uint16
		MaxConnectionAge      time.Duration
		MaxConnectionAgeGrace time.Duration
	}

	Database struct {
		Host     string
		Port     uint16
		User     string
		Password string
		// Name defaults to streamy_<module>.
		Name         string
		SSLMode      string `mapstructure:"sslmode"`
		MaxOpenConns int
		MaxIdleConns int
	}

	Storage struct {
		// Backend must be s3.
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
	}

	NATS struct {
		URL         string `mapstructure:"url"`
		Workers     int
		MaxAttempts int
		MaxAge      time.Duration
		MaxBytes    int64
		AckWait     time.Duration
	}

	Valkey struct {
		Address  string
		Password string
		DB       int `mapstructure:"db"`
	}

	Auth struct {
		Issuer  string
		JWKSURL string `mapstructure:"jwksurl"`
	}

	// Peers is the gRPC target of every module's port, by module.
	Peers map[string]string
}

// Load reads the configuration for module.
func Load(module string) (Config, error) {
	if !slices.Contains(Modules, module) {
		return Config{}, fmt.Errorf("service: %q is not a module", module)
	}

	var c Config
	if err := config.New("service").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("service: load configuration: %w", err)
	}

	if c.Database.Name == "" {
		c.Database.Name = "streamy_" + module
	}
	if c.Storage.Backend != "s3" {
		return Config{}, fmt.Errorf(
			"service: storage.backend is %q; services share object storage, so it must be s3",
			c.Storage.Backend,
		)
	}

	return c, nil
}

// Address is where the HTTP server listens.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// GRPCAddress is where the gRPC server listens.
func (c Config) GRPCAddress() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.GRPC.Port)))
}

// DSN reaches the module's database.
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
