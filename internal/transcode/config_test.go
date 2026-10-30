package transcode

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Load reads ./config/transcode.yaml relative to the working directory, which
// is the repository root when the service runs.
func TestLoadReadsTheConfigFile(t *testing.T) {
	operator := uuid.NewV7().String()
	t.Setenv("STREAMY_TRANSCODE_WORKERS_CONCURRENCY", "4")
	t.Setenv("STREAMY_TRANSCODE_OPERATORS", operator)
	t.Chdir("../..")

	c, err := Load()
	require.NoError(t, err)

	assert.Equal(t, 4, c.Workers.Concurrency)
	assert.Equal(t, time.Minute, c.Workers.LeaseDuration)
	assert.Equal(t, 20*time.Second, c.Workers.RenewInterval)
	assert.Equal(t, 3, c.Workers.MaxAttempts)
	assert.Equal(t, 1, c.Encoder.Threads)
	assert.Equal(t, "veryfast", c.Encoder.Preset)
	assert.Equal(t, []string{"240p", "480p", "720p"}, c.ProfileNames())
	assert.NotEmpty(t, c.Workers.ID)

	p, ok := c.Profile("480p")
	require.True(t, ok)
	assert.Equal(t, 854, p.Width)
	assert.EqualValues(t, 1_200_000, p.VideoBitrate)
	assert.Equal(t, "h264", p.VideoCodec)
	_, ok = c.Profile("9000p")
	assert.False(t, ok)

	assert.True(t, c.IsOperator(uuid.MustParse(operator)))
	assert.False(t, c.IsOperator(uuid.NewV7()))
}

func TestValidate(t *testing.T) {
	valid := func() Config {
		c := Config{Ladder: []Profile{
			{Name: "240p", Width: 426, Height: 240, VideoBitrate: 1, AudioBitrate: 1},
			{Name: "480p", Width: 854, Height: 480, VideoBitrate: 1, AudioBitrate: 1},
		}}
		c.ApplyDefaults()
		return c
	}
	require.NoError(t, valid().Validate())

	for name, mutate := range map[string]func(*Config){
		"no ladder":        func(c *Config) { c.Ladder = nil },
		"repeated name":    func(c *Config) { c.Ladder[1].Name = "240p" },
		"no size":          func(c *Config) { c.Ladder[0].Width = 0 },
		"unknown codec":    func(c *Config) { c.Ladder[0].VideoCodec = "vp9" },
		"out of order":     func(c *Config) { c.Ladder[0], c.Ladder[1] = c.Ladder[1], c.Ladder[0] },
		"renew past lease": func(c *Config) { c.Workers.RenewInterval = c.Workers.LeaseDuration },
		"bad operator":     func(c *Config) { c.Operators = []string{"root"} },
	} {
		c := valid()
		mutate(&c)
		assert.Error(t, c.Validate(), name)
	}
}
