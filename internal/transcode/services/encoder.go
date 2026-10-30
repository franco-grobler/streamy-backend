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

// Encoder is what a worker needs from FFmpeg.
type Encoder interface {
	// Probe reports what the file at path is.
	Probe(ctx context.Context, path string) (models.MediaProbe, error)
	// Encode writes one rung as an fMP4 HLS variant into outDir, as
	// manifest.m3u8, init.mp4 and seg_NNNNN.m4s, reporting the fraction done.
	Encode(ctx context.Context, src string, probe models.MediaProbe, rung Rung, outDir string,
		progress func(float64)) error
	// Thumbnail writes one JPEG frame taken at the given second.
	Thumbnail(ctx context.Context, src string, at float64, out string) error
	// Storyboard writes a sprite sheet of frames spread over the video.
	Storyboard(
		ctx context.Context,
		src string,
		probe models.MediaProbe,
		out string,
	) (Storyboard, error)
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

// EncodeArgs is the FFmpeg command line for one rung.
func EncodeArgs(
	cfg transcode.EncoderConfig,
	src string,
	probe models.MediaProbe,
	rung Rung,
	outDir string,
) []string {
	scale := fmt.Sprintf("scale=-2:%d", rung.ShortSide)
	if probe.Height > probe.Width {
		scale = fmt.Sprintf("scale=%d:-2", rung.ShortSide)
	}

	seg := cfg.SegmentSeconds
	maxrate := rung.VideoBitrate * 11 / 10

	args := []string{
		"-hide_banner", "-nostats", "-loglevel", "error", "-y",
		"-threads", strconv.Itoa(cfg.Threads),
		"-i", src,
		"-map", "0:v:0",
	}
	if probe.HasAudio() {
		args = append(args, "-map", "0:a:0")
	}
	args = append(args,
		"-vf", scale,
		"-c:v", "libx264", "-preset", cfg.Preset, "-profile:v", "main", "-pix_fmt", "yuv420p",
		"-threads", strconv.Itoa(cfg.Threads),
		"-b:v", strconv.FormatInt(rung.VideoBitrate, 10),
		"-maxrate", strconv.FormatInt(maxrate, 10),
		"-bufsize", strconv.FormatInt(2*rung.VideoBitrate, 10),
		// Keyframes on segment boundaries, so every rung's segments align
		// and a player can switch between them at any boundary.
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", seg),
		"-sc_threshold", "0",
	)
	if probe.HasAudio() {
		args = append(
			args,
			"-c:a",
			"aac",
			"-b:a",
			strconv.FormatInt(rung.AudioBitrate, 10),
			"-ac",
			"2",
		)
	}
	args = append(args,
		"-f", "hls",
		"-hls_time", strconv.Itoa(seg),
		"-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", outDir+"/seg_%05d.m4s",
		"-progress", "pipe:1",
		outDir+"/manifest.m3u8",
	)

	return args
}

// Encode implements Encoder.
func (f *FFmpeg) Encode(
	ctx context.Context,
	src string,
	probe models.MediaProbe,
	rung Rung,
	outDir string,
	progress func(float64),
) error {
	cmd := exec.CommandContext(
		ctx,
		f.config.FFmpeg,
		EncodeArgs(f.config, src, probe, rung, outDir)...)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("ffmpeg stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ffmpeg: %w", err)
	}

	ReadProgress(stdout, probe.DurationSeconds, progress)

	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("encode %s: %w: %s", rung.Name, err, firstLine(stderr.String()))
	}

	return nil
}

// ReadProgress reads FFmpeg's -progress output, reporting the fraction of
// duration encoded.
func ReadProgress(r io.Reader, duration float64, progress func(float64)) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		value, ok := strings.CutPrefix(scanner.Text(), "out_time_us=")
		if !ok || progress == nil || duration <= 0 {
			continue
		}
		us, err := strconv.ParseInt(value, 10, 64)
		if err != nil || us < 0 {
			continue
		}
		progress(math.Min(1, float64(us)/1e6/duration))
	}
	_, _ = io.Copy(io.Discard, r)
}

// Thumbnail implements Encoder.
func (f *FFmpeg) Thumbnail(ctx context.Context, src string, at float64, out string) error {
	return f.run(
		ctx,
		"-hide_banner",
		"-loglevel",
		"error",
		"-y",
		"-threads",
		strconv.Itoa(f.config.Threads),
		"-ss",
		strconv.FormatFloat(at, 'f', 3, 64),
		"-i",
		src,
		"-frames:v",
		"1",
		"-vf",
		fmt.Sprintf("scale=-2:%d", f.config.ThumbnailHeight),
		"-q:v",
		"3",
		out,
	)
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

// Storyboard implements Encoder.
func (f *FFmpeg) Storyboard(
	ctx context.Context,
	src string,
	probe models.MediaProbe,
	out string,
) (Storyboard, error) {
	sb := f.config.Storyboard
	layout := StoryboardLayout(sb, probe.DurationSeconds)
	filter := fmt.Sprintf("fps=1/%d,scale=%d:%d:force_original_aspect_ratio=decrease,"+
		"pad=%d:%d:(ow-iw)/2:(oh-ih)/2,tile=%dx%d",
		layout.IntervalSeconds, sb.TileWidth, sb.TileHeight, sb.TileWidth, sb.TileHeight,
		layout.Columns, layout.Rows)

	err := f.run(
		ctx,
		"-hide_banner",
		"-loglevel",
		"error",
		"-y",
		"-threads",
		strconv.Itoa(f.config.Threads),
		"-i",
		src,
		"-vf",
		filter,
		"-frames:v",
		"1",
		"-q:v",
		"4",
		out,
	)

	return layout, err
}

func (f *FFmpeg) run(ctx context.Context, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, f.config.FFmpeg, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("ffmpeg: %w: %s", err, firstLine(stderr.String()))
	}

	return nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")

	return line
}
