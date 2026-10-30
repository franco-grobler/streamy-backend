package video

import (
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the video module's configuration, loaded from config/video.yaml
// and overridden by STREAMY_VIDEO_*. A zero value in Upload, Captions, Media
// or Sweeps takes the default, so tests may pass a partial Config.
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

	// Transport selects the adapters for the ports video consumes: local
	// inside the monolith, remote (gRPC) in micro-services.
	Transport string

	Storage struct {
		// Backend is s3 or local.
		Backend string
	}

	Upload Upload

	Captions struct {
		// URLTTL is how long a pre-signed caption URL is valid for.
		URLTTL time.Duration `mapstructure:"urlttl"`
	}

	Media struct {
		// UploadTTL is how long a pre-signed thumbnail or caption upload
		// URL is valid for.
		UploadTTL time.Duration `mapstructure:"uploadttl"`
	}

	Sweeps Sweeps
}

// Upload tunes resumable upload sessions.
type Upload struct {
	// PartSize is the target size of one part in bytes. S3 refuses parts
	// smaller than MinPartSize other than the last, so a deployment against
	// S3 must not go below it; it allows at most MaxParts, so a larger file
	// gets larger parts.
	PartSize int64 `mapstructure:"partsize"`
	// PresignBatch caps how many part URLs one response carries.
	PresignBatch int `mapstructure:"presignbatch"`
	// SessionTTL is how long a session stays open. The abandoned-upload
	// sweep aborts sessions older than this.
	SessionTTL time.Duration `mapstructure:"sessionttl"`
}

// Sweeps tunes the background work every instance runs.
type Sweeps struct {
	// Publish is how often scheduled publications are looked for.
	Publish time.Duration
	// Abandoned is how often expired upload sessions are aborted.
	Abandoned time.Duration
	// Deletions is how often queued object deletions are retried.
	Deletions time.Duration
	// Batch bounds the rows one sweep claims.
	Batch int
}

// Defaults for the tunables, applied by WithDefaults.
const (
	DefaultPartSize       int64 = 16 << 20
	MinPartSize           int64 = 5 << 20
	MaxParts                    = 10000
	DefaultPresignBatch         = 100
	DefaultSessionTTL           = 24 * time.Hour
	DefaultCaptionURLTTL        = time.Hour
	DefaultMediaUploadTTL       = 15 * time.Minute
	DefaultPublishSweep         = 15 * time.Second
	DefaultAbandonedSweep       = 10 * time.Minute
	DefaultDeletionSweep        = time.Minute
	DefaultSweepBatch           = 100
)

// WithDefaults fills every unset tunable.
func (c Config) WithDefaults() Config {
	if c.Upload.PartSize <= 0 {
		c.Upload.PartSize = DefaultPartSize
	}
	if c.Upload.PresignBatch <= 0 {
		c.Upload.PresignBatch = DefaultPresignBatch
	}
	if c.Upload.SessionTTL <= 0 {
		c.Upload.SessionTTL = DefaultSessionTTL
	}
	if c.Captions.URLTTL <= 0 {
		c.Captions.URLTTL = DefaultCaptionURLTTL
	}
	if c.Media.UploadTTL <= 0 {
		c.Media.UploadTTL = DefaultMediaUploadTTL
	}
	if c.Sweeps.Publish <= 0 {
		c.Sweeps.Publish = DefaultPublishSweep
	}
	if c.Sweeps.Abandoned <= 0 {
		c.Sweeps.Abandoned = DefaultAbandonedSweep
	}
	if c.Sweeps.Deletions <= 0 {
		c.Sweeps.Deletions = DefaultDeletionSweep
	}
	if c.Sweeps.Batch <= 0 {
		c.Sweeps.Batch = DefaultSweepBatch
	}

	return c
}

// Address is the host:port the HTTP server should listen on.
func (c Config) Address() string {
	return net.JoinHostPort(c.Server.Host, strconv.Itoa(int(c.Server.Port)))
}

// DSN builds the libpq connection string for the video database.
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

// Load reads config/video.yaml, relative to the working directory, with
// STREAMY_VIDEO_* overrides, and applies the defaults.
func Load() (Config, error) {
	var c Config
	if err := config.New("video").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("video: load configuration: %w", err)
	}

	return c.WithDefaults(), nil
}
