package transcode

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/pkg/config"
)

// Config is the transcode module's settings, loaded from
// config/transcode.yaml and overridden by STREAMY_TRANSCODE_*.
type Config struct {
	// Operators are the user UUIDs allowed on the operator endpoints. auth
	// mints claims and does not interpret them, so each module decides who
	// its operators are.
	Operators []string

	Workers WorkerConfig
	Encoder EncoderConfig

	// Ladder is the rendition ladder, lowest rung first. Profiles are
	// configuration so an experiment can change the ladder without a rebuild.
	Ladder []Profile
}

// WorkerConfig tunes the worker pool.
type WorkerConfig struct {
	// Concurrency is how many jobs this process encodes at once.
	Concurrency int
	// PollInterval is how often an idle worker looks for work, and how often
	// expired leases are reaped.
	PollInterval time.Duration
	// LeaseDuration is how long a lease lasts without renewal. A worker that
	// dies is noticed this long after its last renewal.
	LeaseDuration time.Duration
	// RenewInterval is how often a busy worker renews its lease. It must be
	// well under LeaseDuration.
	RenewInterval time.Duration
	// MaxAttempts bounds how often a job is leased before it fails for good.
	MaxAttempts int
	// RetryBackoff delays a failed attempt's retry, multiplied by the attempt.
	RetryBackoff time.Duration
	// ProgressInterval throttles job.progressed to one message per job per
	// interval.
	ProgressInterval time.Duration
	// PurgeDelay is how long after a video's deletion its objects are
	// removed, long enough that no worker can still be writing them.
	PurgeDelay time.Duration
	// ID names this worker in leases. Empty uses the host name and process.
	ID string `mapstructure:"id"`
}

// EncoderConfig tunes FFmpeg.
type EncoderConfig struct {
	FFmpeg  string `mapstructure:"ffmpeg"`
	FFprobe string `mapstructure:"ffprobe"`
	// Threads per FFmpeg process.
	Threads int
	// Preset is the libx264 preset; fast ones suit a small machine.
	Preset string
	// SegmentSeconds is the HLS and DASH segment length.
	SegmentSeconds int
	// TempDir holds sources and outputs while a job runs. Empty uses the
	// system default.
	TempDir string
	// Thumbnails is how many thumbnails are taken, spread over the video.
	Thumbnails int
	// ThumbnailHeight is the height thumbnails are scaled to.
	ThumbnailHeight int
	Storyboard      StoryboardConfig
}

// StoryboardConfig shapes the sprite sheet players show while seeking.
type StoryboardConfig struct {
	TileWidth  int
	TileHeight int
	Columns    int
	MaxTiles   int
}

// Profile is one ladder rung.
type Profile struct {
	Name   string
	Width  int
	Height int
	// VideoBitrate and AudioBitrate are in bits per second.
	VideoBitrate int64
	AudioBitrate int64
	// VideoCodec is h264, the only codec this build encodes.
	VideoCodec string
	// AudioCodec is aac.
	AudioCodec string
}

// Load reads the configuration from config/transcode.yaml.
func Load() (Config, error) {
	var c Config
	if err := config.New("transcode").Unmarshal(&c); err != nil {
		return Config{}, fmt.Errorf("transcode: load configuration: %w", err)
	}

	c.ApplyDefaults()

	return c, c.Validate()
}

// ApplyDefaults fills settings left unset.
func (c *Config) ApplyDefaults() {
	w := &c.Workers
	setDefault(&w.Concurrency, 1)
	setDefault(&w.PollInterval, 2*time.Second)
	setDefault(&w.LeaseDuration, time.Minute)
	setDefault(&w.RenewInterval, w.LeaseDuration/3)
	setDefault(&w.MaxAttempts, 3)
	setDefault(&w.RetryBackoff, 10*time.Second)
	setDefault(&w.ProgressInterval, 5*time.Second)
	setDefault(&w.PurgeDelay, 2*w.LeaseDuration)
	if w.ID == "" {
		host, _ := os.Hostname()
		w.ID = host + "-" + strconv.Itoa(os.Getpid())
	}

	e := &c.Encoder
	setDefault(&e.FFmpeg, "ffmpeg")
	setDefault(&e.FFprobe, "ffprobe")
	setDefault(&e.Threads, 1)
	setDefault(&e.Preset, "veryfast")
	setDefault(&e.SegmentSeconds, 4)
	setDefault(&e.Thumbnails, 3)
	setDefault(&e.ThumbnailHeight, 360)
	setDefault(&e.Storyboard.TileWidth, 160)
	setDefault(&e.Storyboard.TileHeight, 90)
	setDefault(&e.Storyboard.Columns, 10)
	setDefault(&e.Storyboard.MaxTiles, 100)

	for i := range c.Ladder {
		setDefault(&c.Ladder[i].VideoCodec, "h264")
		setDefault(&c.Ladder[i].AudioCodec, "aac")
	}
}

// Validate reports settings the module cannot run with.
func (c Config) Validate() error {
	var errs []error

	if len(c.Ladder) == 0 {
		errs = append(errs, errors.New("the ladder has no profiles"))
	}
	seen := map[string]bool{}
	for _, p := range c.Ladder {
		switch {
		case p.Name == "" || seen[p.Name]:
			errs = append(errs, fmt.Errorf("profile name %q is empty or repeated", p.Name))
		case p.Width <= 0 || p.Height <= 0 || p.VideoBitrate <= 0 || p.AudioBitrate <= 0:
			errs = append(errs, fmt.Errorf("profile %s needs a size and bitrates", p.Name))
		case p.VideoCodec != "h264" || p.AudioCodec != "aac":
			errs = append(errs, fmt.Errorf("profile %s: only h264 and aac are encoded", p.Name))
		}
		seen[p.Name] = true
	}
	if !slices.IsSortedFunc(c.Ladder, func(a, b Profile) int { return a.Height - b.Height }) {
		errs = append(errs, errors.New("the ladder must be ordered from the lowest rung"))
	}
	if c.Workers.RenewInterval >= c.Workers.LeaseDuration {
		errs = append(
			errs,
			errors.New("workers.renewInterval must be shorter than workers.leaseDuration"),
		)
	}
	for _, op := range c.Operators {
		if _, err := uuid.Parse(op); err != nil {
			errs = append(errs, fmt.Errorf("operator %q is not a UUID", op))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("transcode: invalid configuration: %w", err)
	}

	return nil
}

// Profile returns the ladder rung named name.
func (c Config) Profile(name string) (Profile, bool) {
	for _, p := range c.Ladder {
		if p.Name == name {
			return p, true
		}
	}

	return Profile{}, false
}

// ProfileNames is the whole ladder, lowest first.
func (c Config) ProfileNames() []string {
	names := make([]string, len(c.Ladder))
	for i, p := range c.Ladder {
		names[i] = p.Name
	}

	return names
}

// IsOperator reports whether id may use the operator endpoints.
func (c Config) IsOperator(id uuid.UUID) bool {
	return slices.Contains(c.Operators, id.String())
}

func setDefault[T comparable](dst *T, value T) {
	var zero T
	if *dst == zero {
		*dst = value
	}
}
