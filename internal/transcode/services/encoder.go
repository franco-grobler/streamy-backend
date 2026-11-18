package services

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
)

// ErrUnencodable marks a source FFmpeg cannot read as a video. Retrying it
// cannot help, so the job fails at once rather than spending its attempts.
var ErrUnencodable = errors.New("the file is not a video that can be encoded")

// Rung is a ladder profile as it applies to one source: the short side the
// output is scaled to, which is the profile's height unless the source is
// smaller than the lowest rung.
type Rung struct {
	transcode.Profile
	ShortSide int
}

// Storyboard describes a sprite sheet.
type Storyboard struct {
	IntervalSeconds int
	Columns         int
	Rows            int
	Tiles           int
}

// Pass is everything one FFmpeg run writes from a source. The source is
// decoded once and split to every output, so a pass costs one decode and one
// process start however many rungs and images it writes.
type Pass struct {
	Rungs []RungOutput
	// Thumbnails are JPEG frames taken at the given seconds.
	Thumbnails []Thumbnail
	// Storyboard is where the sprite sheet goes; empty writes none.
	Storyboard string
}

// RungOutput is one rung of a pass, written into Dir as an fMP4 HLS variant:
// manifest.m3u8, init.mp4 and seg_NNNNN.m4s.
type RungOutput struct {
	Rung
	Dir string
}

// Thumbnail is one JPEG frame of a pass.
type Thumbnail struct {
	At   float64
	Path string
}

// Encoder is what a worker needs from FFmpeg.
type Encoder interface {
	// Probe reports what the file at path is.
	Probe(ctx context.Context, path string) (models.MediaProbe, error)
	// Encode runs one pass over src, reporting the fraction done.
	Encode(ctx context.Context, src string, probe models.MediaProbe, pass Pass,
		progress func(float64)) error
}

// FFmpeg shells out to ffmpeg and ffprobe.
type FFmpeg struct {
	config transcode.EncoderConfig
}

var _ Encoder = (*FFmpeg)(nil)

// NewFFmpeg returns an encoder using the binaries named in config.
func NewFFmpeg(config transcode.EncoderConfig) *FFmpeg {
	return &FFmpeg{config: config}
}

// SelectLadder truncates the ladder at the source, never upscaling. requested
// narrows it to named rungs; empty takes them all. A source smaller than the
// lowest rung still gets that one rung, at the source's own size.
func SelectLadder(ladder []transcode.Profile, requested []string, probe models.MediaProbe) []Rung {
	short := min(probe.Width, probe.Height)

	var candidates []transcode.Profile
	for _, p := range ladder {
		if len(requested) == 0 || contains(requested, p.Name) {
			candidates = append(candidates, p)
		}
	}

	var rungs []Rung
	for _, p := range candidates {
		if p.Height <= short {
			rungs = append(rungs, Rung{Profile: p, ShortSide: p.Height})
		}
	}
	if len(rungs) == 0 && len(candidates) > 0 && short > 0 {
		rungs = append(rungs, Rung{Profile: candidates[0], ShortSide: short &^ 1})
	}

	return rungs
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}

	return false
}

// ffprobeOutput is the part of `ffprobe -print_format json` read here.
type ffprobeOutput struct {
	Streams []struct {
		CodecType      string `json:"codec_type"`
		CodecName      string `json:"codec_name"`
		Width          int    `json:"width"`
		Height         int    `json:"height"`
		FrameRate      string `json:"avg_frame_rate"`
		MimeCodec      string `json:"mime_codec_string"`
		DispositionPic *struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
		BitRate  string `json:"bit_rate"`
		Size     string `json:"size"`
	} `json:"format"`
}

// Probe implements Encoder.
func (f *FFmpeg) Probe(ctx context.Context, path string) (models.MediaProbe, error) {
	ctx, span := transcode.Tracer.Start(ctx, "transcode.probe")
	defer span.End()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, f.config.FFprobe, "-v", "error", "-print_format", "json",
		"-show_format", "-show_streams", path)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return models.MediaProbe{}, ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return models.MediaProbe{}, fmt.Errorf(
				"%w: %s",
				ErrUnencodable,
				firstLine(stderr.String()),
			)
		}

		return models.MediaProbe{}, fmt.Errorf("run ffprobe: %w", err)
	}

	return ParseProbe(stdout.Bytes())
}

// ParseProbe reads ffprobe's JSON.
func ParseProbe(data []byte) (models.MediaProbe, error) {
	var out ffprobeOutput
	if err := json.Unmarshal(data, &out); err != nil {
		return models.MediaProbe{}, fmt.Errorf("%w: unreadable probe: %v", ErrUnencodable, err)
	}

	var (
		probe  models.MediaProbe
		codecs []string
	)
	for _, s := range out.Streams {
		switch {
		case s.CodecType == "video" && probe.VideoCodec == "" &&
			(s.DispositionPic == nil || s.DispositionPic.AttachedPic == 0):
			probe.VideoCodec = s.CodecName
			probe.Width, probe.Height = s.Width, s.Height
			probe.FrameRate = parseRate(s.FrameRate)
			if s.MimeCodec != "" {
				codecs = append(codecs, s.MimeCodec)
			}
		case s.CodecType == "audio" && probe.AudioCodec == "":
			probe.AudioCodec = s.CodecName
			if s.MimeCodec != "" {
				codecs = append(codecs, s.MimeCodec)
			}
		}
	}
	probe.Codecs = strings.Join(codecs, ",")
	probe.DurationSeconds, _ = strconv.ParseFloat(out.Format.Duration, 64)
	probe.BitrateBps, _ = strconv.ParseInt(out.Format.BitRate, 10, 64)
	probe.SizeBytes, _ = strconv.ParseInt(out.Format.Size, 10, 64)

	if probe.VideoCodec == "" || probe.Width <= 0 || probe.Height <= 0 {
		return probe, fmt.Errorf("%w: it has no video stream", ErrUnencodable)
	}
	if probe.DurationSeconds <= 0 {
		return probe, fmt.Errorf("%w: its duration is unknown", ErrUnencodable)
	}

	return probe, nil
}

func parseRate(r string) float64 {
	num, den, ok := strings.Cut(r, "/")
	n, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return 0
	}
	if !ok {
		return n
	}
	d, err := strconv.ParseFloat(den, 64)
	if err != nil || d == 0 {
		return 0
	}

	return n / d
}

// EncodeArgs is the FFmpeg command line for one pass: the source's video
// split once in a filter graph, a branch per output.
func EncodeArgs(
	cfg transcode.EncoderConfig,
	src string,
	probe models.MediaProbe,
	pass Pass,
) []string {
	threads := strconv.Itoa(cfg.Threads)
	args := []string{
		"-hide_banner", "-nostats", "-loglevel", "error", "-y",
		"-progress", "pipe:1",
		"-threads", threads,
		"-i", src,
		"-filter_complex", passGraph(cfg, probe, pass),
		"-filter_complex_threads", threads,
	}

	seg := cfg.SegmentSeconds
	for i, r := range pass.Rungs {
		maxrate := r.VideoBitrate * 11 / 10
		args = append(args, "-map", fmt.Sprintf("[v%d]", i))
		if probe.HasAudio() {
			args = append(args, "-map", "0:a:0")
		}
		args = append(args,
			"-c:v", "libx264", "-preset", cfg.Preset, "-profile:v", "main", "-pix_fmt", "yuv420p",
			"-threads", threads,
			"-b:v", strconv.FormatInt(r.VideoBitrate, 10),
			"-maxrate", strconv.FormatInt(maxrate, 10),
			"-bufsize", strconv.FormatInt(2*r.VideoBitrate, 10),
			// Keyframes on segment boundaries, so every rung's segments align
			// and a player can switch between them at any boundary.
			"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", seg),
			"-sc_threshold", "0",
		)
		if probe.HasAudio() {
			args = append(args,
				"-c:a", "aac", "-b:a", strconv.FormatInt(r.AudioBitrate, 10), "-ac", "2")
		}
		args = append(args,
			"-f", "hls",
			"-hls_time", strconv.Itoa(seg),
			"-hls_playlist_type", "vod",
			"-hls_segment_type", "fmp4",
			"-hls_fmp4_init_filename", "init.mp4",
			"-hls_segment_filename", r.Dir+"/seg_%05d.m4s",
			r.Dir+"/manifest.m3u8",
		)
	}
	for i, t := range pass.Thumbnails {
		args = append(args, "-map", fmt.Sprintf("[t%d]", i), "-frames:v", "1", "-q:v", "3", t.Path)
	}
	if pass.Storyboard != "" {
		args = append(args, "-map", "[sb]", "-frames:v", "1", "-q:v", "4", pass.Storyboard)
	}

	return args
}

// passGraph splits the source's video to a branch per output: each rung
// scaled to its short side, each thumbnail the first frame at or after its
// second, and the storyboard's tiles.
func passGraph(cfg transcode.EncoderConfig, probe models.MediaProbe, pass Pass) string {
	n := len(pass.Rungs) + len(pass.Thumbnails)
	if pass.Storyboard != "" {
		n++
	}

	var g strings.Builder
	fmt.Fprintf(&g, "[0:v:0]split=%d", n)
	for i := range n {
		fmt.Fprintf(&g, "[s%d]", i)
	}

	branch := 0
	for i, r := range pass.Rungs {
		scale := fmt.Sprintf("scale=-2:%d", r.ShortSide)
		if probe.Height > probe.Width {
			scale = fmt.Sprintf("scale=%d:-2", r.ShortSide)
		}
		fmt.Fprintf(&g, ";[s%d]%s[v%d]", branch, scale, i)
		branch++
	}
	for i, t := range pass.Thumbnails {
		// Seconds from the stream's first frame, as -ss counts them; the
		// second trim ends the branch after one frame, so the split stops
		// feeding it.
		fmt.Fprintf(&g, ";[s%d]setpts=PTS-STARTPTS,trim=start=%s,trim=end_frame=1,scale=-2:%d[t%d]",
			branch, strconv.FormatFloat(t.At, 'f', 3, 64), cfg.ThumbnailHeight, i)
		branch++
	}
	if pass.Storyboard != "" {
		sb := cfg.Storyboard
		layout := StoryboardLayout(sb, probe.DurationSeconds)
		fmt.Fprintf(&g, ";[s%d]fps=1/%d,scale=%d:%d:force_original_aspect_ratio=decrease,"+
			"pad=%d:%d:(ow-iw)/2:(oh-ih)/2,tile=%dx%d[sb]",
			branch, layout.IntervalSeconds, sb.TileWidth, sb.TileHeight, sb.TileWidth,
			sb.TileHeight, layout.Columns, layout.Rows)
	}

	return g.String()
}

// Encode implements Encoder.
func (f *FFmpeg) Encode(
	ctx context.Context,
	src string,
	probe models.MediaProbe,
	pass Pass,
	progress func(float64),
) error {
	cmd := exec.CommandContext(ctx, f.config.FFmpeg, EncodeArgs(f.config, src, probe, pass)...)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("ffmpeg stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ffmpeg: %w", err)
	}

	ReadProgress(stdout, probe.DurationSeconds*probe.FrameRate, progress)

	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("encode: %w: %s", err, firstLine(stderr.String()))
	}

	return nil
}

// ReadProgress reads FFmpeg's -progress output, reporting the fraction of
// frames encoded. It counts frames rather than out_time, which over several
// outputs follows the one furthest behind: a thumbnail, done at one frame.
// frame counts the first output's, which is a rung whenever the pass has one.
func ReadProgress(r io.Reader, frames float64, progress func(float64)) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		if progress == nil {
			continue
		}
		line := scanner.Text()
		if line == "progress=end" {
			progress(1)
			continue
		}
		value, ok := strings.CutPrefix(line, "frame=")
		if !ok || frames <= 0 {
			continue
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 0 {
			continue
		}
		progress(math.Min(1, float64(n)/frames))
	}
	_, _ = io.Copy(io.Discard, r)
}

// StoryboardLayout chooses the sheet's grid: one tile per interval, at most
// MaxTiles of them.
func StoryboardLayout(cfg transcode.StoryboardConfig, duration float64) Storyboard {
	maxTiles, columns := max(1, cfg.MaxTiles), max(1, cfg.Columns)
	interval := max(1, int(math.Ceil(duration/float64(maxTiles))))
	tiles := max(1, min(maxTiles, int(duration)/interval))
	cols := min(columns, tiles)

	return Storyboard{
		IntervalSeconds: interval,
		Columns:         cols,
		Rows:            (tiles + cols - 1) / cols,
		Tiles:           tiles,
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")

	return line
}
