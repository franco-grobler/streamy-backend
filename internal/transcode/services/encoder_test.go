package services

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
)

func TestSelectLadderNeverUpscales(t *testing.T) {
	ladder := testConfig().Ladder
	names := func(rungs []Rung) []string {
		var out []string
		for _, r := range rungs {
			out = append(out, r.Name)
		}
		return out
	}

	assert.Equal(t, []string{"240p", "480p", "720p"},
		names(SelectLadder(ladder, nil, models.MediaProbe{Width: 1920, Height: 1080})))
	assert.Equal(t, []string{"240p", "480p"},
		names(SelectLadder(ladder, nil, models.MediaProbe{Width: 854, Height: 480})))
	// Portrait: the short side decides.
	assert.Equal(t, []string{"240p", "480p", "720p"},
		names(SelectLadder(ladder, nil, models.MediaProbe{Width: 720, Height: 1280})))
	// Restricted to requested rungs.
	assert.Equal(t, []string{"480p"},
		names(SelectLadder(ladder, []string{"480p"}, models.MediaProbe{Width: 1920, Height: 1080})))

	// Smaller than the lowest rung: that rung, at the source's size, evened.
	small := SelectLadder(ladder, nil, models.MediaProbe{Width: 321, Height: 181})
	require.Len(t, small, 1)
	assert.Equal(t, "240p", small[0].Name)
	assert.Equal(t, 180, small[0].ShortSide)

	assert.Empty(t, SelectLadder(ladder, nil, models.MediaProbe{}))
	assert.Empty(
		t,
		SelectLadder(ladder, []string{"9000p"}, models.MediaProbe{Width: 1920, Height: 1080}),
	)
}

const probeJSON = `{
  "streams": [
    {"codec_type": "video", "codec_name": "mjpeg", "width": 100, "height": 100,
     "disposition": {"attached_pic": 1}},
    {"codec_type": "video", "codec_name": "h264", "width": 1920, "height": 1080,
     "avg_frame_rate": "30000/1001", "mime_codec_string": "avc1.640028"},
    {"codec_type": "audio", "codec_name": "aac", "mime_codec_string": "mp4a.40.2"}
  ],
  "format": {"duration": "12.500000", "bit_rate": "4000000", "size": "6250000"}
}`

func TestParseProbe(t *testing.T) {
	p, err := ParseProbe([]byte(probeJSON))
	require.NoError(t, err)
	assert.Equal(t, models.MediaProbe{
		DurationSeconds: 12.5, Width: 1920, Height: 1080, FrameRate: 30000.0 / 1001,
		VideoCodec: "h264", AudioCodec: "aac", Codecs: "avc1.640028,mp4a.40.2",
		BitrateBps: 4_000_000, SizeBytes: 6_250_000,
	}, p)
	assert.True(t, p.HasAudio())

	for name, input := range map[string]string{
		"not json":    "nope",
		"no video":    `{"streams":[{"codec_type":"audio","codec_name":"aac"}],"format":{"duration":"3"}}`,
		"no duration": `{"streams":[{"codec_type":"video","codec_name":"h264","width":2,"height":2}],"format":{}}`,
	} {
		_, err := ParseProbe([]byte(input))
		assert.ErrorIs(t, err, ErrUnencodable, name)
	}

	assert.InDelta(t, 25.0, parseRate("25"), 0.001)
	assert.Zero(t, parseRate("1/0"))
	assert.Zero(t, parseRate("x/1"))
	assert.Zero(t, parseRate("1/x"))
}

func TestEncodeArgs(t *testing.T) {
	cfg := testConfig().Encoder
	rungs := []RungOutput{
		{Rung: Rung{Profile: testConfig().Ladder[0], ShortSide: 240}, Dir: "/out/240p"},
		{Rung: Rung{Profile: testConfig().Ladder[1], ShortSide: 480}, Dir: "/out/480p"},
	}
	pass := Pass{
		Rungs:      rungs,
		Thumbnails: []Thumbnail{{At: 2.5, Path: "/out/t0.jpg"}},
		Storyboard: "/out/sb.jpg",
	}
	source := models.MediaProbe{Width: 1920, Height: 1080, AudioCodec: "aac", DurationSeconds: 3.2}

	args := strings.Join(EncodeArgs(cfg, "/in", source, pass), " ")
	assert.Equal(t, 1, strings.Count(args, "-i /in"), "the source is read once")
	assert.Contains(t, args, "-threads 1")
	assert.Contains(t, args, "-filter_complex_threads 1")
	assert.Contains(t, args, "[0:v:0]split=4[s0][s1][s2][s3]")
	assert.Contains(t, args, "[s0]scale=-2:240[v0];[s1]scale=-2:480[v1]")
	assert.Contains(t, args, "[s2]setpts=PTS-STARTPTS,trim=start=2.500,trim=end_frame=1,scale=-2:")
	assert.Contains(t, args, "[s3]fps=1/1,")
	assert.Contains(t, args, "tile=3x1[sb]")
	assert.Contains(t, args, "-preset veryfast")
	assert.Contains(t, args, "-map [v1] -map 0:a:0")
	assert.Contains(t, args, "-b:v 1000000 -maxrate 1100000 -bufsize 2000000")
	assert.Contains(t, args, "-force_key_frames expr:gte(t,n_forced*4)")
	assert.Contains(t, args, "-c:a aac -b:a 128000")
	assert.Contains(t, args, "-hls_segment_type fmp4")
	assert.Contains(t, args, "-hls_segment_filename /out/480p/seg_%05d.m4s /out/480p/manifest.m3u8")
	assert.Contains(t, args, "-map [t0] -frames:v 1 -q:v 3 /out/t0.jpg")
	assert.True(t, strings.HasSuffix(args, "-map [sb] -frames:v 1 -q:v 4 /out/sb.jpg"))

	portrait := strings.Join(EncodeArgs(cfg, "/in", models.MediaProbe{Width: 1080, Height: 1920},
		Pass{Rungs: rungs[1:]}), " ")
	assert.Contains(t, portrait, "[0:v:0]split=1[s0];[s0]scale=480:-2[v0]")
	assert.NotContains(t, portrait, "-c:a", "a silent source gets no audio track")
	assert.NotContains(t, portrait, ".jpg", "a pass without images writes none")
}

func TestFFmpegEncodesEveryOutputInOnePass(t *testing.T) {
	cfg := testConfig().Encoder
	cfg.FFmpeg, cfg.FFprobe = "ffmpeg", "ffprobe"
	if _, err := exec.LookPath(cfg.FFmpeg); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	enc := NewFFmpeg(cfg)
	ctx := context.Background()
	src := filepath.Join("..", "..", "..", "loadtest", "fixtures", "sample.mp4")
	probe, err := enc.Probe(ctx, src)
	require.NoError(t, err)

	dir := t.TempDir()
	pass := Pass{Storyboard: filepath.Join(dir, "sb.jpg")}
	for _, r := range SelectLadder(testConfig().Ladder, nil, probe) {
		pass.Rungs = append(pass.Rungs, RungOutput{Rung: r, Dir: filepath.Join(dir, r.Name)})
		require.NoError(t, os.MkdirAll(filepath.Join(dir, r.Name), 0o750))
	}
	for i := range 2 {
		pass.Thumbnails = append(pass.Thumbnails, Thumbnail{
			At:   probe.DurationSeconds * float64(i+1) / 3,
			Path: filepath.Join(dir, strconv.Itoa(i)+".jpg"),
		})
	}

	var last float64
	require.NoError(t, enc.Encode(ctx, src, probe, pass, func(f float64) { last = f }))
	assert.InDelta(t, 1, last, 0.01)

	for _, r := range pass.Rungs {
		out, err := enc.Probe(ctx, filepath.Join(r.Dir, "manifest.m3u8"))
		require.NoError(t, err, r.Name)
		assert.Equal(t, r.ShortSide, min(out.Width, out.Height), r.Name)
		assert.InDelta(t, probe.DurationSeconds, out.DurationSeconds, 0.1, r.Name)
	}
	for _, path := range []string{pass.Storyboard, pass.Thumbnails[0].Path, pass.Thumbnails[1].Path} {
		info, err := os.Stat(path)
		require.NoError(t, err, path)
		assert.Positive(t, info.Size(), path)
	}
}

func TestReadProgress(t *testing.T) {
	var got []float64
	ReadProgress(
		strings.NewReader("frame=24\nout_time_us=41667\nframe=N/A\nframe=-1\n"+
			"frame=120\nprogress=continue\nprogress=end\n"),
		96,
		func(f float64) { got = append(got, f) },
	)
	assert.Equal(t, []float64{0.25, 1, 1}, got)

	got = nil
	ReadProgress(
		strings.NewReader("frame=1\nprogress=end\n"),
		0,
		func(f float64) { got = append(got, f) },
	)
	assert.Equal(t, []float64{1}, got, "no frame count, only the end")
}

func TestStoryboardLayout(t *testing.T) {
	cfg := transcode.StoryboardConfig{Columns: 10, MaxTiles: 100}

	assert.Equal(
		t,
		Storyboard{IntervalSeconds: 1, Columns: 3, Rows: 1, Tiles: 3},
		StoryboardLayout(cfg, 3.2),
	)
	assert.Equal(
		t,
		Storyboard{IntervalSeconds: 1, Columns: 10, Rows: 5, Tiles: 45},
		StoryboardLayout(cfg, 45),
	)
	assert.Equal(
		t,
		Storyboard{IntervalSeconds: 36, Columns: 10, Rows: 10, Tiles: 100},
		StoryboardLayout(cfg, 3600),
	)
	assert.Equal(
		t,
		Storyboard{IntervalSeconds: 1, Columns: 1, Rows: 1, Tiles: 1},
		StoryboardLayout(cfg, 0.4),
	)
}

func TestFFmpegReportsMissingBinaries(t *testing.T) {
	enc := NewFFmpeg(
		transcode.EncoderConfig{
			FFmpeg:  "/nonexistent/ffmpeg",
			FFprobe: "/nonexistent/ffprobe",
			Threads: 1,
		},
	)
	ctx := context.Background()

	_, err := enc.Probe(ctx, "/x")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUnencodable, "a missing ffprobe is not the file's fault")
	require.Error(t, enc.Encode(ctx, "/x", models.MediaProbe{DurationSeconds: 1},
		Pass{Storyboard: "/y"}, nil))
}

func TestContentTypes(t *testing.T) {
	for name, want := range map[string]string{
		"a.m3u8": "application/vnd.apple.mpegurl", "a.mpd": "application/dash+xml",
		"a.m4s": "video/iso.segment", "a.mp4": "video/mp4", "a.jpg": "image/jpeg", "a": "application/octet-stream",
	} {
		assert.Equal(t, want, contentType(name), name)
	}
}
