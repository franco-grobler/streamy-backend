package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
)

// DASHKey is where a video's MPD is written. blob.Keys has no name for it;
// it sits beside the HLS master playlist.
func DASHKey(videoID string) string { return blob.Keys.Renditions(videoID) + "manifest.mpd" }

// GeneratedThumbnail is the name of the nth thumbnail the encoder took.
// Uploaded thumbnails are video's and named otherwise, so a purge can tell
// the two apart.
func GeneratedThumbnail(n int) string { return "generated-" + strconv.Itoa(n) }

// Pool is the worker pool. Each worker leases one job at a time from the
// shared queue, so replicas of the module share the work, and Concurrency
// bounds how many jobs this process encodes at once.
type Pool struct {
	config  transcode.Config
	store   models.Worker
	purger  models.Purger
	depth   func(context.Context) (map[string]int64, error)
	blob    blob.Store
	encoder Encoder
	logger  *slog.Logger
	metrics *Metrics

	busy atomic.Int64
	wake chan struct{}
}

// NewPool builds the pool. depth reports the backlog per profile for the
// queue.depth gauge.
func NewPool(
	config transcode.Config,
	store models.Worker,
	purger models.Purger,
	depth func(context.Context) (map[string]int64, error),
	objects blob.Store,
	encoder Encoder,
	logger *slog.Logger,
) *Pool {
	if logger == nil {
		logger = slog.Default()
	}

	return &Pool{
		config:  config,
		store:   store,
		purger:  purger,
		depth:   depth,
		blob:    objects,
		encoder: encoder,
		logger:  logger,
		metrics: NewMetrics(),
		wake:    make(chan struct{}, max(1, config.Workers.Concurrency)),
	}
}

// Busy is how many of this process's workers hold a job.
func (p *Pool) Busy() int64 { return p.busy.Load() }

// Wake prompts an idle worker to look for work now rather than at its next
// poll, when this process has just enqueued a job.
func (p *Pool) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Run starts the workers, the lease reaper and the purge sweep, and blocks
// until ctx ends and every worker has stopped.
func (p *Pool) Run(ctx context.Context) error {
	reg, err := transcode.Meter.RegisterCallback(
		p.observe,
		p.metrics.QueueDepth,
		p.metrics.WorkersBusy,
	)
	if err == nil {
		defer func() { _ = reg.Unregister() }()
	}

	var wg sync.WaitGroup
	for slot := range max(1, p.config.Workers.Concurrency) {
		wg.Go(func() { p.work(ctx, p.config.Workers.ID+"/"+strconv.Itoa(slot)) })
	}
	wg.Go(func() { p.sweep(ctx) })
	wg.Wait()

	return nil
}

func (p *Pool) observe(ctx context.Context, o metric.Observer) error {
	o.ObserveInt64(p.metrics.WorkersBusy, p.busy.Load())

	if p.depth == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	depth, err := p.depth(ctx)
	if err != nil {
		return err
	}
	for _, name := range p.config.ProfileNames() {
		o.ObserveInt64(
			p.metrics.QueueDepth,
			depth[name],
			metric.WithAttributes(attribute.String("profile", name)),
		)
	}

	return nil
}

func (p *Pool) work(ctx context.Context, workerID string) {
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-p.wake:
		}

		worked, err := p.RunOnce(ctx, workerID)
		if err != nil && ctx.Err() == nil {
			p.logger.Error("transcode: worker", "worker", workerID, "error", err)
		}
		if worked {
			// There may be more; look again at once.
			timer.Reset(0)
		} else {
			timer.Reset(p.config.Workers.PollInterval)
		}
	}
}

func (p *Pool) sweep(ctx context.Context) {
	ticker := time.NewTicker(p.config.Workers.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		if _, err := p.Reap(ctx); err != nil && ctx.Err() == nil {
			p.logger.Error("transcode: reap expired leases", "error", err)
		}
		if err := p.Purge(ctx); err != nil && ctx.Err() == nil {
			p.logger.Error("transcode: purge deleted videos", "error", err)
		}
	}
}

// Reap returns jobs whose worker died to the queue.
func (p *Pool) Reap(ctx context.Context) (int, error) {
	expired, err := p.store.Reap(ctx)
	if err != nil {
		return 0, err
	}

	for _, e := range expired {
		p.metrics.LeaseExpirations.Add(ctx, 1)
		p.logger.Warn("transcode: lease expired", "job", e.JobID, "video", e.VideoID,
			"attempts", e.Attempts, "requeued", e.Requeued)
		if !e.Requeued {
			p.metrics.JobFailures.Add(
				ctx,
				1,
				metric.WithAttributes(attribute.String("cause", "lease_expired")),
			)
		}
	}
	if len(expired) > 0 {
		p.Wake()
	}

	return len(expired), nil
}

// Purge deletes the objects of videos deleted at least PurgeDelay ago:
// renditions, generated thumbnails and the storyboard. Uploaded thumbnails
// are video's to delete.
func (p *Pool) Purge(ctx context.Context) error {
	ids, err := p.purger.PendingPurges(ctx, p.config.Workers.PurgeDelay, 50)
	if err != nil {
		return err
	}

	for _, id := range ids {
		vid := id.String()
		var errs []error
		for obj, err := range p.blob.List(ctx, blob.Keys.Renditions(vid)) {
			if err != nil {
				errs = append(errs, err)
				break
			}
			errs = append(errs, p.blob.Delete(ctx, obj.Key))
		}
		prefix := strings.TrimSuffix(blob.Keys.Thumbnail(vid, "x"), "x.jpg")
		for obj, err := range p.blob.List(ctx, prefix) {
			if err != nil {
				errs = append(errs, err)
				break
			}
			if strings.HasPrefix(strings.TrimPrefix(obj.Key, prefix), "generated-") {
				errs = append(errs, p.blob.Delete(ctx, obj.Key))
			}
		}
		errs = append(errs, p.blob.Delete(ctx, blob.Keys.Storyboard(vid)))

		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("purge %s: %w", vid, err)
		}
		if err := p.purger.MarkPurged(ctx, id); err != nil {
			return err
		}
	}

	return nil
}

// RunOnce leases and processes one job, reporting whether there was one.
func (p *Pool) RunOnce(ctx context.Context, workerID string) (bool, error) {
	job, err := p.store.Lease(ctx, workerID, p.config.Workers.LeaseDuration)
	if err != nil || job == nil {
		return false, err
	}

	return true, p.process(ctx, workerID, job)
}

func (p *Pool) process(ctx context.Context, workerID string, job *models.Job) error {
	p.busy.Add(1)
	defer p.busy.Add(-1)

	lease := models.Lease{JobID: job.ID, WorkerID: workerID, Attempt: job.Attempts}
	p.metrics.QueueWait.Record(ctx, time.Since(job.QueuedAt).Seconds())

	// Continue the trace of the upload that caused the job, so an upload
	// and its encode are one trace in both builds.
	parent := otel.GetTextMapPropagator().Extract(context.WithoutCancel(ctx),
		propagation.MapCarrier(job.TraceHeader))
	spanCtx, span := transcode.Tracer.Start(parent, "transcode.job", trace.WithAttributes(
		attribute.String("streamy.job_id", job.ID.String()),
		attribute.String("streamy.video_id", job.VideoID.String()),
		attribute.Int("streamy.attempt", job.Attempts),
	))
	defer span.End()

	// The job runs under ctx's cancellation and stops if the lease is lost.
	jobCtx, cancel := context.WithCancelCause(spanCtx)
	defer cancel(nil)
	stop := context.AfterFunc(ctx, func() { cancel(context.Canceled) })
	defer stop()

	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		p.renew(jobCtx, lease, cancel)
	}()

	err := p.encode(jobCtx, lease, job)
	cancel(nil)
	<-renewed

	cause := context.Cause(jobCtx)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, models.ErrLeaseLost) || errors.Is(cause, models.ErrLeaseLost):
		// Cancelled, deleted, or reclaimed after this worker stalled: the
		// job is no longer this worker's to report on.
		p.metrics.JobFailures.Add(
			ctx,
			1,
			metric.WithAttributes(attribute.String("cause", "lease_lost")),
		)
		p.logger.Warn("transcode: lease lost", "job", job.ID, "worker", workerID)

		return nil
	case ctx.Err() != nil:
		// Shutting down: hand the job back without spending the attempt.
		if err := p.store.Release(context.WithoutCancel(ctx), lease); err != nil &&
			!errors.Is(err, models.ErrLeaseLost) {
			return fmt.Errorf("release job %s: %w", job.ID, err)
		}

		return nil
	}

	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())

	permanent := errors.Is(err, ErrUnencodable) || errors.Is(err, blob.ErrNotFound)
	p.metrics.JobFailures.Add(
		ctx,
		1,
		metric.WithAttributes(attribute.String("cause", failureCause(err))),
	)

	outcome, ferr := p.store.Fail(ctx, lease, reason(err), permanent, p.config.Workers.RetryBackoff)
	if ferr != nil && !errors.Is(ferr, models.ErrLeaseLost) {
		return fmt.Errorf("record failure of job %s: %w", job.ID, ferr)
	}
	p.logger.Warn("transcode: attempt failed", "job", job.ID, "attempt", outcome.Attempts,
		"requeued", outcome.Requeued, "error", err)

	return nil
}

func failureCause(err error) string {
	switch {
	case errors.Is(err, ErrUnencodable):
		return "unencodable"
	case errors.Is(err, blob.ErrNotFound):
		return "source_missing"
	case errors.Is(err, errStorage):
		return "storage"
	default:
		return "encode"
	}
}

// reason is what the creator is told.
func reason(err error) string {
	switch {
	case errors.Is(err, blob.ErrNotFound):
		return "the uploaded file could not be found"
	default:
		msg := err.Error()
		if len(msg) > 500 {
			msg = msg[:500]
		}

		return msg
	}
}

var errStorage = errors.New("storage")

func (p *Pool) renew(ctx context.Context, lease models.Lease, cancel context.CancelCauseFunc) {
	ticker := time.NewTicker(p.config.Workers.RenewInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		err := p.store.Renew(ctx, lease, p.config.Workers.LeaseDuration)
		if errors.Is(err, models.ErrLeaseLost) {
			cancel(models.ErrLeaseLost)
			return
		}
		if err != nil && ctx.Err() == nil {
			// The lease is still good until it expires; try again next tick.
			p.logger.Warn("transcode: renew lease", "job", lease.JobID, "error", err)
		}
	}
}

// progress throttles job.progressed to one message per ProgressInterval.
type progress struct {
	pool  *Pool
	lease models.Lease
	last  time.Time
}

func (t *progress) report(ctx context.Context, state models.JobState, fraction float64) {
	if time.Since(t.last) < t.pool.config.Workers.ProgressInterval {
		return
	}
	t.last = time.Now()

	if err := t.pool.store.Progress(ctx, t.lease, state, float32(fraction), true); err != nil &&
		ctx.Err() == nil && !errors.Is(err, models.ErrLeaseLost) {
		t.pool.logger.Warn("transcode: record progress", "job", t.lease.JobID, "error", err)
	}
}

func (p *Pool) encode(ctx context.Context, lease models.Lease, job *models.Job) error {
	tmp, err := os.MkdirTemp(p.config.Encoder.TempDir, "transcode-")
	if err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	if err := p.store.SetState(ctx, lease, models.JobProbing, 0.01); err != nil {
		return err
	}

	src := filepath.Join(tmp, "source")
	if err := p.download(ctx, job.SourceKey, src); err != nil {
		return err
	}

	probe, err := p.encoder.Probe(ctx, src)
	if err != nil {
		return err
	}

	rungs := SelectLadder(p.config.Ladder, job.Profiles, probe)
	if len(rungs) == 0 {
		return fmt.Errorf("%w: no ladder rung applies to it", ErrUnencodable)
	}

	names := make([]string, len(rungs))
	for i, r := range rungs {
		names[i] = r.Name
	}
	tasks, err := p.store.SetProbe(ctx, lease, probe, names)
	if err != nil {
		return err
	}
	byProfile := map[string]models.Task{}
	for _, t := range tasks {
		byProfile[t.Profile] = t
	}

	var pending []todo
	for _, rung := range rungs {
		task := byProfile[rung.Name]
		if task.State == models.TaskCompleted {
			// Done on an earlier attempt; the task is the unit retried.
			continue
		}
		pending = append(pending, todo{rung: rung, task: task})
	}

	// One pass decodes the source once for every rung and the images. A
	// failed pass cannot say which rung failed it, so a retry encodes a rung
	// per pass: a rung that keeps failing then fails alone, and the others
	// complete.
	passes := [][]todo{pending}
	if job.Attempts > 1 {
		passes = nil
		for _, t := range pending {
			passes = append(passes, []todo{t})
		}
	}
	if len(passes) == 0 {
		passes = [][]todo{nil}
	}

	track := &progress{pool: p, lease: lease}
	done := len(rungs) - len(pending)
	for i, pass := range passes {
		var images Pass
		if i == len(passes)-1 {
			images = p.imagePass(probe, tmp)
		}
		if err := p.runPass(ctx, lease, job, pass, images, probe, src, tmp, func(f float64) {
			track.report(ctx, models.JobEncoding,
				0.05+0.9*(float64(done)+f*float64(len(pass)))/float64(len(rungs)))
		}); err != nil {
			return err
		}
		done += len(pass)
	}

	if err := p.store.SetState(ctx, lease, models.JobPackaging, 0.95); err != nil {
		return err
	}

	return p.pack(ctx, lease, job, probe, tmp)
}

func (p *Pool) download(ctx context.Context, key, dst string) error {
	r, _, err := p.blob.Get(ctx, key)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return err
		}

		return fmt.Errorf("%w: download source: %w", errStorage, err)
	}
	defer func() { _ = r.Close() }()

	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return fmt.Errorf("%w: download source: %w", errStorage, err)
	}

	return f.Close()
}

// todo is a rung still to encode, with the task it completes.
type todo struct {
	rung Rung
	task models.Task
}

// imagePass is the thumbnails and storyboard, written into tmp.
func (p *Pool) imagePass(probe models.MediaProbe, tmp string) Pass {
	n := p.config.Encoder.Thumbnails
	pass := Pass{Storyboard: filepath.Join(tmp, "storyboard.jpg")}
	for i := range n {
		pass.Thumbnails = append(pass.Thumbnails, Thumbnail{
			At:   probe.DurationSeconds * float64(i+1) / float64(n+1),
			Path: filepath.Join(tmp, GeneratedThumbnail(i)+".jpg"),
		})
	}

	return pass
}

// runPass encodes the given rungs, and whatever images pass holds, in one
// FFmpeg run, then uploads each rendition and completes its task.
func (p *Pool) runPass(
	ctx context.Context, lease models.Lease, job *models.Job, todos []todo, pass Pass,
	probe models.MediaProbe, src, tmp string, report func(float64),
) error {
	names := make([]string, len(todos))
	for i, t := range todos {
		names[i] = t.rung.Name
	}
	ctx, span := transcode.Tracer.Start(ctx, "transcode.pass", trace.WithAttributes(
		attribute.StringSlice("streamy.profiles", names)))
	defer span.End()

	fail := func(err error, todos []todo) error {
		span.RecordError(err)
		if ctx.Err() == nil {
			for _, t := range todos {
				_ = p.store.FailTask(ctx, lease, t.task.ID, reason(err))
			}
		}

		return err
	}

	for _, t := range todos {
		if err := p.store.StartTask(ctx, lease, t.task.ID); err != nil {
			return err
		}
		out := filepath.Join(tmp, t.rung.Name)
		if err := os.MkdirAll(out, 0o750); err != nil {
			return err
		}
		pass.Rungs = append(pass.Rungs, RungOutput{Rung: t.rung, Dir: out})
	}

	started := time.Now()
	if err := p.encoder.Encode(ctx, src, probe, pass, report); err != nil {
		return fail(err, todos)
	}
	elapsed := time.Since(started).Seconds()

	for i, t := range todos {
		r, err := p.uploadRendition(ctx, job.VideoID, t.rung, probe, pass.Rungs[i].Dir)
		if err == nil {
			err = p.store.CompleteTask(ctx, lease, t.task.ID, r)
		}
		if err != nil {
			return fail(err, todos[i:])
		}

		attrs := metric.WithAttributes(attribute.String("profile", t.rung.Name),
			attribute.String("source.resolution", strconv.Itoa(min(probe.Width, probe.Height))+"p"))
		p.metrics.JobDuration.Record(ctx, elapsed, attrs)
		if probe.DurationSeconds > 0 {
			p.metrics.RealtimeFactor.Record(ctx, elapsed/probe.DurationSeconds, attrs)
		}
	}

	return nil
}

func contentType(name string) string {
	switch filepath.Ext(name) {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".mpd":
		return "application/dash+xml"
	case ".m4s":
		return "video/iso.segment"
	case ".mp4":
		return "video/mp4"
	case ".jpg":
		return "image/jpeg"
	default:
		return "application/octet-stream"
	}
}

func (p *Pool) putFile(
	ctx context.Context,
	key, path string,
	meta map[string]string,
) (int64, error) {
	f, err := os.Open(path) //nolint:gosec // The path is one the worker created.
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if _, err := p.blob.Put(ctx, key, f, blob.PutOptions{
		ContentType: contentType(path), Size: info.Size(), Metadata: meta,
	}); err != nil {
		return 0, fmt.Errorf("%w: put %s: %w", errStorage, key, err)
	}

	return info.Size(), nil
}

func (p *Pool) putBytes(ctx context.Context, key string, data []byte) error {
	if _, err := p.blob.Put(ctx, key, strings.NewReader(string(data)), blob.PutOptions{
		ContentType: contentType(key), Size: int64(len(data)),
	}); err != nil {
		return fmt.Errorf("%w: put %s: %w", errStorage, key, err)
	}

	return nil
}

// uploadRendition writes a variant's files under its prefix and describes
// the result from what was actually produced.
func (p *Pool) uploadRendition(
	ctx context.Context, videoID uuid.UUID, rung Rung, source models.MediaProbe, dir string,
) (models.Rendition, error) {
	playlist := filepath.Join(dir, "manifest.m3u8")
	out, err := p.encoder.Probe(ctx, playlist)
	if err != nil {
		return models.Rendition{}, fmt.Errorf("probe %s output: %w", rung.Name, err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return models.Rendition{}, err
	}

	prefix := blob.Keys.RenditionPrefix(videoID.String(), rung.Name)
	var size int64
	// The playlist goes last, so a variant whose playlist exists has all of
	// its segments.
	for _, e := range entries {
		if e.Name() == "manifest.m3u8" {
			continue
		}
		n, err := p.putFile(ctx, prefix+e.Name(), filepath.Join(dir, e.Name()), nil)
		if err != nil {
			return models.Rendition{}, err
		}
		size += n
	}
	n, err := p.putFile(ctx, prefix+"manifest.m3u8", playlist, nil)
	if err != nil {
		return models.Rendition{}, err
	}
	size += n

	codecs := out.Codecs
	if codecs == "" {
		codecs = "avc1.4d401f"
		if source.HasAudio() {
			codecs += ",mp4a.40.2"
		}
	}

	r := models.Rendition{
		Profile:         rung.Name,
		Width:           out.Width,
		Height:          out.Height,
		BitrateBps:      rung.VideoBitrate * 11 / 10,
		VideoCodec:      "h264",
		Codecs:          codecs,
		ObjectKey:       prefix + "manifest.m3u8",
		DurationSeconds: out.DurationSeconds,
		SizeBytes:       size,
	}
	if source.HasAudio() {
		r.AudioCodec = "aac"
		r.BitrateBps += rung.AudioBitrate
	}

	return r, nil
}

// pack writes the master playlist, the MPD, thumbnails and the storyboard,
// then completes the job.
func (p *Pool) pack(
	ctx context.Context,
	lease models.Lease,
	job *models.Job,
	probe models.MediaProbe,
	tmp string,
) error {
	ctx, span := transcode.Tracer.Start(ctx, "transcode.package")
	defer span.End()

	vid := job.VideoID.String()
	renditions, err := p.store.Renditions(ctx, job.ID)
	if err != nil {
		return err
	}

	variants := map[string]Variant{}
	averages := map[string]int64{}
	for _, r := range renditions {
		v, err := p.readVariant(ctx, r.ObjectKey)
		if err != nil {
			return err
		}
		variants[r.Profile] = v
		if r.DurationSeconds > 0 {
			averages[r.Profile] = int64(float64(r.SizeBytes*8) / r.DurationSeconds)
		}
	}

	// Images first: they are public and referenced by nothing transcode
	// commits.
	if err := p.images(ctx, vid, probe, tmp); err != nil {
		return err
	}

	if err := p.putBytes(
		ctx,
		DASHKey(vid),
		[]byte(DASHManifest(renditions, variants)),
	); err != nil {
		return err
	}
	master := MasterPlaylist(renditions, averages, probe.FrameRate)
	if err := p.putBytes(ctx, blob.Keys.Master(vid), []byte(master)); err != nil {
		return err
	}

	if err := p.store.Complete(ctx, lease, blob.Keys.Master(vid), DASHKey(vid)); err != nil {
		return err
	}
	p.metrics.Attempts.Record(ctx, int64(job.Attempts))

	return nil
}

func (p *Pool) readVariant(ctx context.Context, key string) (Variant, error) {
	r, _, err := p.blob.Get(ctx, key)
	if err != nil {
		return Variant{}, fmt.Errorf("%w: read %s: %w", errStorage, key, err)
	}
	defer func() { _ = r.Close() }()

	text, err := io.ReadAll(r)
	if err != nil {
		return Variant{}, fmt.Errorf("%w: read %s: %w", errStorage, key, err)
	}

	return ParseVariant(string(text))
}

// images uploads the thumbnails and storyboard the last pass wrote.
func (p *Pool) images(
	ctx context.Context,
	vid string,
	probe models.MediaProbe,
	tmp string,
) error {
	for i := range p.config.Encoder.Thumbnails {
		if _, err := p.putFile(
			ctx,
			blob.Keys.Thumbnail(vid, GeneratedThumbnail(i)),
			filepath.Join(tmp, GeneratedThumbnail(i)+".jpg"),
			nil,
		); err != nil {
			return err
		}
	}

	sb := p.config.Encoder.Storyboard
	layout := StoryboardLayout(sb, probe.DurationSeconds)
	_, err := p.putFile(ctx, blob.Keys.Storyboard(vid), filepath.Join(tmp, "storyboard.jpg"),
		map[string]string{
			"interval":    strconv.Itoa(layout.IntervalSeconds),
			"columns":     strconv.Itoa(layout.Columns),
			"rows":        strconv.Itoa(layout.Rows),
			"tiles":       strconv.Itoa(layout.Tiles),
			"tile-width":  strconv.Itoa(sb.TileWidth),
			"tile-height": strconv.Itoa(sb.TileHeight),
		})

	return err
}
