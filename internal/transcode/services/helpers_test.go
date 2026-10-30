package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	transcodemigrations "github.com/franco-grobler/streamy-backend/migrations/transcode"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

func testConfig() transcode.Config {
	c := transcode.Config{
		Ladder: []transcode.Profile{
			{Name: "240p", Width: 426, Height: 240, VideoBitrate: 300_000, AudioBitrate: 64_000},
			{Name: "480p", Width: 854, Height: 480, VideoBitrate: 1_000_000, AudioBitrate: 128_000},
			{
				Name:         "720p",
				Width:        1280,
				Height:       720,
				VideoBitrate: 2_500_000,
				AudioBitrate: 128_000,
			},
		},
	}
	c.Workers.ID = "test"
	c.Workers.PollInterval = 20 * time.Millisecond
	c.Workers.LeaseDuration = 10 * time.Second
	c.Workers.RenewInterval = 20 * time.Millisecond
	c.Workers.ProgressInterval = time.Millisecond
	c.Workers.RetryBackoff = time.Millisecond
	c.Workers.MaxAttempts = 3
	c.Encoder.Thumbnails = 2
	c.ApplyDefaults()

	return c
}

type fixture struct {
	db    *pgtest.DB
	store *Store
	blob  *blob.Local
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB,
		migrate.Module{Schema: "transcode", FS: transcodemigrations.FS()})
	require.NoError(t, err)

	ob, err := outbox.New("transcode")
	require.NoError(t, err)

	store, err := blob.NewLocal(t.TempDir(), "http://blob.test", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return &fixture{db: db, store: NewStore(db.DB, ob), blob: store}
}

func (f *fixture) enqueue(t *testing.T, videoID uuid.UUID) *models.Job {
	t.Helper()
	job, created, err := f.store.Enqueue(context.Background(), nil, models.NewJob{
		VideoID: videoID, SourceKey: blob.Keys.Source(videoID.String()),
		Profiles: []string{"240p", "480p", "720p"}, MaxAttempts: 3,
	})
	require.NoError(t, err)
	require.True(t, created)

	return job
}

func (f *fixture) putSource(t *testing.T, videoID uuid.UUID) {
	t.Helper()
	_, err := f.blob.Put(context.Background(), blob.Keys.Source(videoID.String()),
		strings.NewReader("source bytes"), blob.PutOptions{Size: -1})
	require.NoError(t, err)
}

func (f *fixture) subjects(t *testing.T) []string {
	t.Helper()
	rows, err := f.db.Query(`select subject from transcode.outbox order by id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}

	return out
}

// expire makes every lease look as if its worker died.
func (f *fixture) expire(t *testing.T) {
	t.Helper()
	f.db.MustExec(t, `update transcode.jobs set lease_expires_at = now() - interval '1 second'
		where lease_expires_at is not null`)
}

// fakeEncoder writes plausible HLS output without running FFmpeg.
type fakeEncoder struct {
	mu       sync.Mutex
	source   models.MediaProbe
	probeErr error
	// failures makes a profile fail this many times before succeeding.
	failures map[string]int
	encoded  []string
	// block, when set, holds Encode until the context ends.
	block   bool
	started chan struct{}
}

func newFakeEncoder() *fakeEncoder {
	return &fakeEncoder{
		source: models.MediaProbe{
			DurationSeconds: 10, Width: 1280, Height: 720, FrameRate: 30,
			VideoCodec: "h264", AudioCodec: "aac", BitrateBps: 3_000_000, SizeBytes: 1000,
		},
		failures: map[string]int{},
		started:  make(chan struct{}, 10),
	}
}

func (e *fakeEncoder) Probe(_ context.Context, path string) (models.MediaProbe, error) {
	if strings.HasSuffix(path, "manifest.m3u8") {
		profile := filepath.Base(filepath.Dir(path))
		h := map[string]int{"240p": 240, "480p": 480, "720p": 720}[profile]
		return models.MediaProbe{
			DurationSeconds: 10, Width: h * 16 / 9, Height: h, VideoCodec: "h264",
			AudioCodec: "aac", Codecs: "avc1.4d401f,mp4a.40.2",
		}, nil
	}
	if e.probeErr != nil {
		return models.MediaProbe{}, e.probeErr
	}

	return e.source, nil
}

func (e *fakeEncoder) Encode(
	ctx context.Context,
	_ string,
	_ models.MediaProbe,
	rung Rung,
	outDir string,
	progress func(float64),
) error {
	e.started <- struct{}{}
	if e.block {
		<-ctx.Done()
		return ctx.Err()
	}

	e.mu.Lock()
	e.encoded = append(e.encoded, rung.Name)
	fail := e.failures[rung.Name] > 0
	if fail {
		e.failures[rung.Name]--
	}
	e.mu.Unlock()
	if fail {
		return errors.New("encoder ran out of memory")
	}

	progress(0.5)
	progress(1)
	files := map[string]string{
		"init.mp4":      "init",
		"seg_00000.m4s": "segment zero",
		"seg_00001.m4s": "segment one",
		"manifest.m3u8": "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
			"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.000000,\nseg_00000.m4s\n#EXTINF:4.000000,\nseg_00001.m4s\n" +
			"#EXT-X-ENDLIST\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(outDir, name), []byte(body), 0o600); err != nil {
			return err
		}
	}

	return nil
}

func (e *fakeEncoder) Thumbnail(_ context.Context, _ string, at float64, out string) error {
	return os.WriteFile(out, fmt.Appendf(nil, "jpeg at %.1f", at), 0o600)
}

func (e *fakeEncoder) Storyboard(
	_ context.Context,
	_ string,
	p models.MediaProbe,
	out string,
) (Storyboard, error) {
	return StoryboardLayout(
			transcode.StoryboardConfig{Columns: 10, MaxTiles: 100},
			p.DurationSeconds,
		),
		os.WriteFile(
			out,
			[]byte("sprite"),
			0o600,
		)
}

func (e *fakeEncoder) encodedProfiles() []string {
	e.mu.Lock()
	defer e.mu.Unlock()

	return append([]string(nil), e.encoded...)
}

func (f *fixture) pool(config transcode.Config, enc Encoder) *Pool {
	return NewPool(config, f.store, f.store, f.store.DepthByProfile, f.blob, enc, nil)
}
