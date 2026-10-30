package search_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/search"
)

func TestWithDefaults(t *testing.T) {
	c := search.Config{}.WithDefaults()
	assert.Equal(t, search.DefaultPageLimit, c.Pages.DefaultLimit)
	assert.Equal(t, search.DefaultSuggestLimit, c.Suggest.DefaultLimit)
	assert.Equal(t, search.DefaultRankTimeout, c.Suggest.RankTimeout)
	assert.Equal(t, search.DefaultReindexBatch, c.Reindex.Batch)
	assert.Equal(t, search.DefaultReindexInterval, c.Reindex.Interval)
	assert.Equal(t, search.DefaultReindexPoll, c.Reindex.Poll)
	assert.Equal(t, search.DefaultReindexStaleAfter, c.Reindex.StaleAfter)

	var set search.Config
	set.Reindex.Batch = 3
	set.Suggest.RankTimeout = time.Second
	set = set.WithDefaults()
	assert.Equal(t, 3, set.Reindex.Batch, "a set value is kept")
	assert.Equal(t, time.Second, set.Suggest.RankTimeout)
}

func TestIsOperator(t *testing.T) {
	op, other := uuid.NewV7(), uuid.NewV7()
	c := search.Config{Operators: []string{"junk", op.String()}}

	assert.True(t, c.IsOperator(op))
	assert.False(t, c.IsOperator(other))
	assert.False(t, search.Config{}.IsOperator(op), "nobody by default")
}

func TestAddressAndDSN(t *testing.T) {
	var c search.Config
	c.Server.Port = 8088
	c.Database.Host, c.Database.Port, c.Database.User = "db", 5432, "streamy"
	c.Database.Password, c.Database.Name, c.Database.SSLMode = "pw", "streamy_search", "disable"

	assert.Equal(t, ":8088", c.Address())
	assert.Equal(t,
		"host=db port=5432 user=streamy password=pw dbname=streamy_search sslmode=disable",
		c.DSN())
}

// The committed config/search.yaml must load, durations and all, and an
// environment variable must override it.
func TestLoad(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(filepath.Join(wd, "..", ".."))
	t.Setenv("STREAMY_SEARCH_SUGGEST_RANKTIMEOUT", "50ms")

	c, err := search.Load()
	require.NoError(t, err)

	assert.Equal(t, uint16(8088), c.Server.Port)
	assert.Equal(t, "streamy_search", c.Database.Name)
	assert.Equal(t, 20, c.Pages.DefaultLimit)
	assert.Equal(t, 10, c.Suggest.DefaultLimit)
	assert.Equal(t, 50*time.Millisecond, c.Suggest.RankTimeout)
	assert.Equal(t, 100, c.Reindex.Batch)
	assert.Equal(t, 200*time.Millisecond, c.Reindex.Interval)
	assert.Equal(t, 5*time.Second, c.Reindex.Poll)
	assert.Equal(t, 5*time.Minute, c.Reindex.StaleAfter)
	assert.Empty(t, c.Operators)
	assert.Equal(t, "remote", c.Transport)
}

// A value of the wrong shape fails decoding rather than loading as zero.
func TestLoadFailsOnABadValue(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "config"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config", "search.yaml"),
		[]byte("reindex: 5\n"), 0o600))
	t.Chdir(dir)

	_, err := search.Load()
	assert.Error(t, err)
}
