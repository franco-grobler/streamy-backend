package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// The access decisions, which the handlers map onto status codes.
var (
	// ErrNoVideo is a video that does not exist or is private: 404.
	ErrNoVideo = errors.New("playback: no such video")
	// ErrForbidden is a video that exists and this caller may not watch,
	// such as one not yet published: 403.
	ErrForbidden = errors.New("playback: not watchable by this caller")
	// ErrAgeRestricted is a published video that is age-restricted, refused
	// because the caller's restricted mode is on: 403, with its own type so
	// a player can say why.
	ErrAgeRestricted = errors.New("playback: age-restricted, and restricted mode is on")
	// ErrUnavailable is a visibility that could not be established: 503.
	// Guessing wrong would expose a private video.
	ErrUnavailable = errors.New("playback: visibility could not be established")
	// ErrNoRenditions is a video that has not finished encoding: 409.
	ErrNoRenditions = errors.New("playback: no renditions yet")
)

// Caption is a subtitle track found in storage.
type Caption struct {
	Language string
	Key      string
}

// Catalogue answers what a player needs about a video. Renditions, manifest
// text, metadata and caption lists are cached; the access decision never is.
type Catalogue struct {
	video     videocontract.Port
	transcode transcodecontract.Port
	blob      blob.Store
	metrics   *Metrics

	videos     *ttlCache[uuid.UUID, *videocontract.Video]
	renditions *ttlCache[uuid.UUID, *transcodecontract.GetRenditionsResponse]
	texts      *ttlCache[textKey, string]
	captions   *ttlCache[uuid.UUID, []Caption]
}

type textKey struct {
	video uuid.UUID
	job   string
	key   string
}

// NewCatalogue builds the catalogue.
func NewCatalogue(
	config playback.Config,
	video videocontract.Port,
	transcode transcodecontract.Port,
	store blob.Store,
	metrics *Metrics,
	now func() time.Time,
) *Catalogue {
	ttl, size := config.Cache.TTL, config.Cache.MaxEntries

	return &Catalogue{
		video:     video,
		transcode: transcode,
		blob:      store,
		metrics:   metrics,
		videos:    newTTLCache[uuid.UUID, *videocontract.Video](ttl, size, now),
		renditions: newTTLCache[uuid.UUID, *transcodecontract.GetRenditionsResponse](
			ttl,
			size,
			now,
		),
		texts:    newTTLCache[textKey, string](ttl, size, now),
		captions: newTTLCache[uuid.UUID, []Caption](ttl, size, now),
	}
}

func (c *Catalogue) hit(ctx context.Context, kind string, hit bool) {
	c.metrics.CacheHits.Add(ctx, 1, metric.WithAttributes(
		attribute.String("cache", kind), attribute.Bool("hit", hit)))
}

// Access asks video whether viewer may watch the video, every time, and
// returns its metadata when it may. The metadata comes from the cache and
// may be nil when video could not supply it: the player then starts without
// a title rather than not at all.
func (c *Catalogue) Access(
	ctx context.Context,
	viewer *uuid.UUID,
	videoID uuid.UUID,
) (*videocontract.Video, error) {
	ctx, span := playback.Tracer.Start(ctx, "video.IsVisibleTo")
	req := &videocontract.IsVisibleToRequest{VideoIds: []string{videoID.String()}}
	if viewer != nil {
		req.ViewerId = viewer.String()
	}

	started := time.Now()
	resp, err := c.video.IsVisibleTo(ctx, req)
	c.metrics.AccessCheck.Record(ctx, time.Since(started).Seconds())
	span.End()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	meta := c.Video(ctx, videoID)
	if !resp.GetVisible()[videoID.String()] {
		// Telling 403 from 404 uses cached metadata, which only affects which
		// refusal is given, never whether one is. Within the cache's TTL a
		// video just made private can still get a 403 (age_restricted or
		// not) rather than a 404; the refusal itself is never stale.
		if meta == nil || meta.GetVisibility() == videocontract.Visibility_VISIBILITY_PRIVATE {
			return nil, ErrNoVideo
		}
		if meta.GetAgeRestricted() && meta.GetStatus() == videocontract.Status_STATUS_PUBLISHED {
			return nil, ErrAgeRestricted
		}

		return nil, ErrForbidden
	}

	return meta, nil
}

// Video is the video's cached metadata, or nil when it does not exist or
// video failed to answer.
func (c *Catalogue) Video(ctx context.Context, videoID uuid.UUID) *videocontract.Video {
	if v, ok := c.videos.get(videoID); ok {
		c.hit(ctx, "video", true)
		return v
	}
	c.hit(ctx, "video", false)

	ctx, span := playback.Tracer.Start(ctx, "video.GetVideos")
	defer span.End()
	resp, err := c.video.GetVideos(
		ctx,
		&videocontract.GetVideosRequest{VideoIds: []string{videoID.String()}},
	)
	if err != nil {
		span.RecordError(err)
		return nil
	}

	v := resp.GetVideos()[videoID.String()]
	c.videos.set(videoID, v)

	return v
}

// Renditions is the video's rendition set, cached until the next completed
// job.
func (c *Catalogue) Renditions(
	ctx context.Context,
	videoID uuid.UUID,
) (*transcodecontract.GetRenditionsResponse, error) {
	if r, ok := c.renditions.get(videoID); ok {
		c.hit(ctx, "renditions", true)
		return r, nil
	}
	c.hit(ctx, "renditions", false)

	ctx, span := playback.Tracer.Start(ctx, "transcode.GetRenditions")
	defer span.End()
	resp, err := c.transcode.GetRenditions(
		ctx,
		&transcodecontract.GetRenditionsRequest{VideoId: videoID.String()},
	)
	if err != nil {
		span.RecordError(err)
		return nil, fmt.Errorf("get renditions: %w", err)
	}
	if len(resp.GetRenditions()) == 0 {
		// Not cached: the job may complete at any moment.
		return nil, ErrNoRenditions
	}
	c.renditions.set(videoID, resp)

	return resp, nil
}

// Text is a manifest's stored text, cached by the job that produced it.
func (c *Catalogue) Text(ctx context.Context, videoID uuid.UUID, job, key string) (string, error) {
	k := textKey{video: videoID, job: job, key: key}
	if t, ok := c.texts.get(k); ok {
		c.hit(ctx, "manifest", true)
		return t, nil
	}
	c.hit(ctx, "manifest", false)

	r, _, err := c.blob.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", key, err)
	}
	defer func() { _ = r.Close() }()

	data, err := io.ReadAll(r)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", key, err)
	}
	c.texts.set(k, string(data))

	return string(data), nil
}

// Captions lists the video's subtitle tracks, which video writes under
// captions/.
func (c *Catalogue) Captions(ctx context.Context, videoID uuid.UUID) []Caption {
	if cs, ok := c.captions.get(videoID); ok {
		return cs
	}

	prefix := path.Dir(blob.Keys.Caption(videoID.String(), "x")) + "/"
	var out []Caption
	for obj, err := range c.blob.List(ctx, prefix) {
		if err != nil {
			// Degrade: play without captions rather than not at all.
			return nil
		}
		lang, ok := strings.CutSuffix(strings.TrimPrefix(obj.Key, prefix), ".vtt")
		if ok && lang != "" && !strings.Contains(lang, "/") {
			out = append(out, Caption{Language: lang, Key: obj.Key})
		}
	}
	c.captions.set(videoID, out)

	return out
}

// InvalidateRenditions drops a video's rendition set and manifests, when a
// job completes.
func (c *Catalogue) InvalidateRenditions(videoID uuid.UUID) {
	c.renditions.deleteFunc(func(k uuid.UUID) bool { return k == videoID })
	c.texts.deleteFunc(func(k textKey) bool { return k.video == videoID })
}

// InvalidateVideo drops a video's metadata and caption list.
func (c *Catalogue) InvalidateVideo(videoID uuid.UUID) {
	c.videos.deleteFunc(func(k uuid.UUID) bool { return k == videoID })
	c.captions.deleteFunc(func(k uuid.UUID) bool { return k == videoID })
}

// Invalidate drops everything cached about a video.
func (c *Catalogue) Invalidate(videoID uuid.UUID) {
	c.InvalidateRenditions(videoID)
	c.InvalidateVideo(videoID)
}
