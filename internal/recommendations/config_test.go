package recommendations

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadReadsTheConfigFile(t *testing.T) {
	t.Setenv("STREAMY_RECOMMENDATIONS_JOBS_CONCURRENCY", "3")
	t.Chdir("../..")

	c, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 3, c.Jobs.Concurrency)
	assert.Equal(t, "default", c.ActiveProfile)
	require.Len(t, c.Profiles, 2)
	assert.InDelta(t, 0.3, c.Profiles[0].Weights.DiversityPenalty, 1e-9)
	assert.Equal(t, 200, c.Profiles[1].CandidatePoolSize)
	assert.Equal(t, 14*24*time.Hour, c.Signals.HalfLife)
	assert.Equal(t, "ZZ", c.Trending.GlobalRegion)
	assert.Equal(t, 50*time.Millisecond, c.Suggest.Budget)
	require.Len(t, c.Categories, 15)

	music, ok := c.Category(uuid.MustParse("01928000-0000-7000-8000-000000000003"))
	require.True(t, ok)
	assert.Equal(t, "Music", music.Label)
	assert.Contains(t, music.Keywords, "song")
}

func TestDefaults(t *testing.T) {
	c := Config{}
	c.ApplyDefaults()
	require.NoError(t, c.Validate())
	assert.Equal(t, []Profile{DefaultProfile}, c.Profiles)
	assert.Equal(t, "default", c.ActiveProfile)
	assert.NotEmpty(t, c.Jobs.ID)
	assert.Equal(t, 30, c.Limit(0))
	assert.Equal(t, 7, c.Limit(7))
	assert.Equal(t, 100, c.Limit(1000), "capped")

	p, ok := c.Profile("default")
	assert.True(t, ok)
	assert.Equal(t, DefaultProfile, p)
	_, ok = c.Profile("missing")
	assert.False(t, ok)
	_, ok = c.Category(uuid.NewV7())
	assert.False(t, ok)

	op := uuid.NewV7()
	c.Operators = []string{op.String()}
	assert.True(t, c.IsOperator(op))
	assert.False(t, c.IsOperator(uuid.NewV7()))

	lower := Config{Trending: TrendingConfig{GlobalRegion: "za"}}
	lower.ApplyDefaults()
	assert.Equal(t, "ZA", lower.Trending.GlobalRegion)
}

func TestValidate(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"repeated profile": func(c *Config) { c.Profiles = append(c.Profiles, c.Profiles[0]) },
		"empty pool":       func(c *Config) { c.Profiles[0].CandidatePoolSize = -1 },
		"unknown active":   func(c *Config) { c.ActiveProfile = "nope" },
		"limits":           func(c *Config) { c.Ranking.MaxLimit = 1 },
		"half-life":        func(c *Config) { c.Signals.HalfLife = -time.Second },
		"region":           func(c *Config) { c.Trending.GlobalRegion = "ZZZ" },
		"lease":            func(c *Config) { c.Jobs.PollInterval = time.Hour },
		"operator":         func(c *Config) { c.Operators = []string{"root"} },
		"category":         func(c *Config) { c.Categories = []Category{{ID: "music"}} },
	} {
		c := Config{}
		c.ApplyDefaults()
		mutate(&c)
		assert.Error(t, c.Validate(), name)
	}
}
