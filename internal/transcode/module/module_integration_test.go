package module

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/services"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func testConfig() transcode.Config {
	c := transcode.Config{
		Operators: []string{uuid.NewV7().String()},
		Ladder: []transcode.Profile{
			{Name: "240p", Width: 426, Height: 240, VideoBitrate: 300_000, AudioBitrate: 64_000},
			{Name: "360p", Width: 640, Height: 360, VideoBitrate: 600_000, AudioBitrate: 96_000},
			{Name: "480p", Width: 854, Height: 480, VideoBitrate: 1_000_000, AudioBitrate: 128_000},
		},
	}
	c.Workers.ID = "test"
	c.Workers.PollInterval = 50 * time.Millisecond
	c.Workers.LeaseDuration = 30 * time.Second
	c.Workers.RenewInterval = 5 * time.Second
	c.Workers.ProgressInterval = time.Millisecond
	c.Encoder.Preset = "ultrafast"
	c.Encoder.SegmentSeconds = 1
	c.Encoder.Thumbnails = 2
	c.ApplyDefaults()

	return c
}

type env struct {
	db     *pgtest.DB
	store  *blob.Local
	module *Module
}

func newEnv(t *testing.T, config transcode.Config) *env {
	t.Helper()

	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	store, err := blob.NewLocal(t.TempDir(), "http://blob.test", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	m, err := New(config, platform.Deps{
		DB: db.DB, DSN: db.DSN, Bus: bus.NewMemory(bus.MemoryOptions{}), Blob: store,
	}, Ports{})
	require.NoError(t, err)

	return &env{db: db, store: store, module: m}
}

// deliver hands an event to a consumer the way the bus would.
func deliver[T any, PT interface {
	*T
	proto.Message
}](t *testing.T, e *env, consumer string, h outbox.TypedHandler[PT], msg bus.Message) {
	t.Helper()
	require.NoError(
		t,
		outbox.On[T, PT](e.module.outbox, e.db.DB, consumer, h)(context.Background(), msg),
	)
}

func uploadMessage(t *testing.T, videoID uuid.UUID, key string) bus.Message {
	t.Helper()
	msg, err := bus.NewMessage(context.Background(), videocontract.SubjectUploadCompleted,
		&videocontract.VideoUploadCompleted{
			VideoId: videoID.String(), ChannelId: uuid.NewV7().String(),
			SourceObjectKey: key, OccurredAt: timestamppb.Now(),
		})
	require.NoError(t, err)

	return msg
}

func (e *env) upload(t *testing.T, videoID uuid.UUID, key string) bus.Message {
	t.Helper()
	msg := uploadMessage(t, videoID, key)
	deliver(t, e, consumerUpload, e.module.onUploadCompleted, msg)

	return msg
}

func (e *env) outboxSubjects(t *testing.T) []string {
	t.Helper()
	rows, err := e.db.Query(`select subject from transcode.outbox order by id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var subjects []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		subjects = append(subjects, s)
	}

	return subjects
}

func (e *env) payload(t *testing.T, subject string, dst proto.Message) {
	t.Helper()
	var data []byte
	require.NoError(t, e.db.QueryRow(`select payload from transcode.outbox where subject = $1
		order by id desc limit 1`, subject).Scan(&data))
	require.NoError(t, proto.Unmarshal(data, dst))
}

func (e *env) exists(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.store.Stat(context.Background(), key)
	if err == nil {
		return true
	}
	require.ErrorIs(t, err, blob.ErrNotFound)

	return false
}

func (e *env) read(t *testing.T, key string) string {
	t.Helper()
	r, _, err := e.store.Get(context.Background(), key)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(r)
	require.NoError(t, err)

	return string(data)
}

// makeClip writes a three-second 640x360 test clip with a tone, using
// FFmpeg's own test sources.
func makeClip(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not on PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not on PATH")
	}

	path := filepath.Join(t.TempDir(), "clip.mp4")
	out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-threads", "1",
		"-f", "lavfi", "-i", "testsrc=size=640x360:rate=24:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-threads", "1",
		"-c:a", "aac", "-shortest", path).CombinedOutput()
	require.NoError(t, err, string(out))

	return path
}

func (e *env) putSource(t *testing.T, videoID uuid.UUID, path string) string {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // A test file.
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	key := blob.Keys.Source(videoID.String())
	_, err = e.store.Put(context.Background(), key, f, blob.PutOptions{Size: -1})
	require.NoError(t, err)

	return key
}

// The whole pipeline against real FFmpeg: an upload becomes a truncated
// ladder of fMP4 HLS variants, a master playlist, an MPD, thumbnails and a
// storyboard, and the job completes with the probed duration.
func TestEndToEndEncodeWithFFmpeg(t *testing.T) {
	clip := makeClip(t)
	e := newEnv(t, testConfig())
	ctx := context.Background()

	videoID := uuid.NewV7()
	key := e.putSource(t, videoID, clip)
	msg := e.upload(t, videoID, key)

	// A redelivery, and a second event for the same video, create nothing.
	deliver(t, e, consumerUpload, e.module.onUploadCompleted, msg)
	e.upload(t, videoID, key)
	var jobs int
	require.NoError(t, e.db.QueryRow(`select count(*) from transcode.jobs`).Scan(&jobs))
	assert.Equal(t, 1, jobs)

	worked, err := e.module.Pool().RunOnce(ctx, "test/0")
	require.NoError(t, err)
	require.True(t, worked)

	vid := videoID.String()
	master := e.read(t, blob.Keys.Master(vid))
	assert.Contains(t, master, "#EXTM3U")
	assert.Contains(t, master, "240p/manifest.m3u8")
	assert.Contains(t, master, "360p/manifest.m3u8")
	assert.NotContains(t, master, "480p", "a 360p source is never upscaled")
	assert.Contains(t, master, "RESOLUTION=426x240")
	assert.Contains(t, master, "RESOLUTION=640x360")
	assert.Contains(t, master, `CODECS="avc1.`)
	assert.Contains(t, master, "mp4a.40.2")

	for _, profile := range []string{"240p", "360p"} {
		prefix := blob.Keys.RenditionPrefix(vid, profile)
		variant, err := services.ParseVariant(e.read(t, prefix+"manifest.m3u8"))
		require.NoError(t, err)
		assert.Equal(t, "init.mp4", variant.Init)
		assert.True(t, e.exists(t, prefix+"init.mp4"))
		require.NotEmpty(t, variant.Segments)
		for _, s := range variant.Segments {
			assert.True(t, e.exists(t, prefix+s.URI), s.URI)
		}
		assert.InDelta(t, 3.0, variant.Duration(), 0.2)
	}
	assert.False(t, e.exists(t, blob.Keys.RenditionPrefix(vid, "480p")+"manifest.m3u8"))

	mpd := e.read(t, services.DASHKey(vid))
	assert.Contains(t, mpd, `<Representation id="240p"`)
	assert.Contains(t, mpd, `media="360p/seg_00000.m4s"`)
	assert.Contains(t, mpd, `sourceURL="240p/init.mp4"`)

	assert.True(t, e.exists(t, blob.Keys.Thumbnail(vid, "generated-0")))
	assert.True(t, e.exists(t, blob.Keys.Thumbnail(vid, "generated-1")))
	story, err := e.store.Stat(ctx, blob.Keys.Storyboard(vid))
	require.NoError(t, err)
	assert.Positive(t, story.Size)

	// The port reports what was produced.
	port := e.module.Port()
	status, err := port.GetJobStatus(ctx, &contract.GetJobStatusRequest{VideoId: vid})
	require.NoError(t, err)
	assert.Equal(t, contract.JobState_JOB_STATE_COMPLETED, status.GetJob().GetState())
	assert.InDelta(t, 1.0, status.GetJob().GetProgress(), 0.001)
	assert.EqualValues(t, 1, status.GetJob().GetAttempts())

	renditions, err := port.GetRenditions(ctx, &contract.GetRenditionsRequest{VideoId: vid})
	require.NoError(t, err)
	require.Len(t, renditions.GetRenditions(), 2)
	assert.Equal(t, "240p", renditions.GetRenditions()[0].GetProfile())
	assert.EqualValues(t, 240, renditions.GetRenditions()[0].GetHeight())
	assert.Equal(t, "aac", renditions.GetRenditions()[1].GetAudioCodec())
	assert.Equal(t, blob.Keys.Master(vid), renditions.GetHlsManifestKey())
	assert.Equal(t, services.DASHKey(vid), renditions.GetDashManifestKey())
	assert.Equal(t, status.GetJob().GetJobId(), renditions.GetJobId())

	// The lifecycle went out through the outbox, completion carrying the
	// probed duration.
	subjects := e.outboxSubjects(t)
	assert.Equal(t, contract.SubjectJobStarted, subjects[0])
	assert.Contains(t, subjects, contract.SubjectJobProgressed)
	assert.Equal(t, contract.SubjectJobCompleted, subjects[len(subjects)-1])
	var completed contract.TranscodeJobCompleted
	e.payload(t, contract.SubjectJobCompleted, &completed)
	assert.EqualValues(t, 3, completed.GetDurationSeconds())
	assert.Equal(t, vid, completed.GetVideoId())

	// Nothing is left to do.
	worked, err = e.module.Pool().RunOnce(ctx, "test/0")
	require.NoError(t, err)
	assert.False(t, worked)
}

// A file that is not a video fails at once, without spending its attempts.
func TestUnencodableSourceFailsPermanently(t *testing.T) {
	makeClip(t) // Skips without FFmpeg.
	e := newEnv(t, testConfig())
	ctx := context.Background()

	videoID := uuid.NewV7()
	key := blob.Keys.Source(videoID.String())
	_, err := e.store.Put(
		ctx,
		key,
		strings.NewReader("this is not a video"),
		blob.PutOptions{Size: -1},
	)
	require.NoError(t, err)
	e.upload(t, videoID, key)

	_, err = e.module.Pool().RunOnce(ctx, "test/0")
	require.NoError(t, err)

	status, err := e.module.Port().
		GetJobStatus(ctx, &contract.GetJobStatusRequest{VideoId: videoID.String()})
	require.NoError(t, err)
	assert.Equal(t, contract.JobState_JOB_STATE_FAILED, status.GetJob().GetState())
	assert.Contains(t, status.GetJob().GetFailureReason(), "not a video")
	assert.EqualValues(t, 1, status.GetJob().GetAttempts())

	var failed contract.TranscodeJobFailed
	e.payload(t, contract.SubjectJobFailed, &failed)
	assert.Equal(t, videoID.String(), failed.GetVideoId())
}
