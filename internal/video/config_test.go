package video_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/video"
)

func TestWithDefaults(t *testing.T) {
	c := video.Config{}.WithDefaults()

	assert.Equal(t, video.DefaultPartSize, c.Upload.PartSize)
	assert.Equal(t, video.DefaultPresignBatch, c.Upload.PresignBatch)
	assert.Equal(t, video.DefaultSessionTTL, c.Upload.SessionTTL)
	assert.Equal(t, video.DefaultCaptionURLTTL, c.Captions.URLTTL)
	assert.Equal(t, video.DefaultMediaUploadTTL, c.Media.UploadTTL)
	assert.Equal(t, video.DefaultPublishSweep, c.Sweeps.Publish)
	assert.Equal(t, video.DefaultAbandonedSweep, c.Sweeps.Abandoned)
	assert.Equal(t, video.DefaultDeletionSweep, c.Sweeps.Deletions)
	assert.Equal(t, video.DefaultSweepBatch, c.Sweeps.Batch)

	var set video.Config
	set.Upload.PartSize = 7
	set.Sweeps.Batch = 3
	set = set.WithDefaults()
	assert.Equal(t, int64(7), set.Upload.PartSize, "a set value is kept")
	assert.Equal(t, 3, set.Sweeps.Batch)
}

func TestAddressAndDSN(t *testing.T) {
	var c video.Config
	c.Server.Port = 8082
	c.Database.Host, c.Database.Port, c.Database.User = "db", 5432, "streamy"
	c.Database.Password, c.Database.Name, c.Database.SSLMode = "pw", "streamy_video", "disable"

	assert.Equal(t, ":8082", c.Address())
	assert.Equal(
		t,
		"host=db port=5432 user=streamy password=pw dbname=streamy_video sslmode=disable",
		c.DSN(),
	)
}

// The committed config/video.yaml must load, durations and all, and an
// environment variable must override it.
func TestLoad(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(filepath.Join(wd, "..", ".."))
	t.Setenv("STREAMY_VIDEO_UPLOAD_SESSIONTTL", "2h")
	t.Setenv("STREAMY_VIDEO_MEDIA_UPLOADTTL", "5m")

	c, err := video.Load()
	require.NoError(t, err)

	assert.Equal(t, uint16(8082), c.Server.Port)
	assert.Equal(t, int64(16<<20), c.Upload.PartSize)
	assert.Equal(t, 2*time.Hour, c.Upload.SessionTTL)
	assert.Equal(t, time.Hour, c.Captions.URLTTL)
	assert.Equal(t, 5*time.Minute, c.Media.UploadTTL)
	assert.Equal(t, 15*time.Second, c.Sweeps.Publish)
	assert.Equal(t, 10*time.Minute, c.Sweeps.Abandoned)
	assert.Equal(t, "remote", c.Transport)
}
