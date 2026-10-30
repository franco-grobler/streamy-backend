package playlists_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/playlists"
)

func TestWithDefaults(t *testing.T) {
	c := playlists.Config{}.WithDefaults()
	assert.Equal(t, playlists.DefaultPageLimit, c.Pages.DefaultLimit)
	assert.Equal(t, playlists.DefaultMaxScale, c.Ordering.MaxScale)

	var set playlists.Config
	set.Pages.DefaultLimit = 5
	set.Ordering.MaxScale = 3
	set = set.WithDefaults()
	assert.Equal(t, 5, set.Pages.DefaultLimit, "a set value is kept")
	assert.Equal(t, 3, set.Ordering.MaxScale)
}

func TestAddressAndDSN(t *testing.T) {
	var c playlists.Config
	c.Server.Port = 8087
	c.Database.Host, c.Database.Port, c.Database.User = "db", 5432, "streamy"
	c.Database.Password, c.Database.Name, c.Database.SSLMode = "pw", "streamy_playlists", "disable"

	assert.Equal(t, ":8087", c.Address())
	assert.Equal(t,
		"host=db port=5432 user=streamy password=pw dbname=streamy_playlists sslmode=disable",
		c.DSN())
}

// The committed config/playlists.yaml must load, and an environment variable
// must override it.
func TestLoad(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(filepath.Join(wd, "..", ".."))
	t.Setenv("STREAMY_PLAYLISTS_ORDERING_MAXSCALE", "12")

	c, err := playlists.Load()
	require.NoError(t, err)

	assert.Equal(t, uint16(8087), c.Server.Port)
	assert.Equal(t, "streamy_playlists", c.Database.Name)
	assert.Equal(t, 30, c.Pages.DefaultLimit)
	assert.Equal(t, 12, c.Ordering.MaxScale)
	assert.Equal(t, "remote", c.Transport)
}

// A value of the wrong shape fails decoding rather than loading as zero.
func TestLoadFailsOnABadValue(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "config"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config", "playlists.yaml"),
		[]byte("pages: 5\n"), 0o600))
	t.Chdir(dir)

	_, err := playlists.Load()
	assert.Error(t, err)
}
