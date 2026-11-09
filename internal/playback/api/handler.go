package api

import (
	"context"
	"errors"
	"net/http"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	"github.com/franco-grobler/streamy-backend/internal/playback/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/schemas"
)

// Service implements Handler.
type Service struct {
	config    playback.Config
	catalogue *services.Catalogue
	recorder  *services.Recorder
	store     models.Store
	blob      blob.Store
	metrics   *services.Metrics
}

var _ Handler = (*Service)(nil)

// NewService returns the handler.
func NewService(
	config playback.Config,
	catalogue *services.Catalogue,
	recorder *services.Recorder,
	store models.Store,
	objects blob.Store,
	metrics *services.Metrics,
) *Service {
	return &Service{
		config:    config,
		catalogue: catalogue,
		recorder:  recorder,
		store:     store,
		blob:      objects,
		metrics:   metrics,
	}
}

func viewer(ctx context.Context) *uuid.UUID {
	if c, ok := authn.FromContext(ctx); ok {
		return &c.UserID
	}

	return nil
}

// refusal maps an access decision onto its status.
func refusal(err error, videoID uuid.UUID) error {
	switch {
	case errors.Is(err, services.ErrNoVideo):
		return apierr.NotFound("video", videoID)
	case errors.Is(err, services.ErrForbidden):
		return apierr.Forbidden("this video cannot be watched by this caller")
	case errors.Is(err, services.ErrAgeRestricted):
		return apierr.New(http.StatusForbidden, "age_restricted", "Age-restricted video").
			WithDetail("video %s is age-restricted, and restricted mode applies to this "+
				"viewer: it is on, or whether it is on could not be checked", videoID)
	case errors.Is(err, services.ErrUnavailable):
		return apierr.New(503, "unavailable", "Service Unavailable").
			WithDetail("visibility could not be established, so playback is refused rather than guessed")
	case errors.Is(err, services.ErrNoRenditions):
		return apierr.Conflict("the video has no renditions yet")
	default:
		return err
	}
}

func (s *Service) sign(ttl time.Duration) services.Signer {
	return func(ctx context.Context, key string) (string, error) {
		return s.blob.Presign(ctx, key, blob.OpGet, ttl)
	}
}

func duration(meta *videocontract.Video, fallback float64) float64 {
	if d := float64(meta.GetDurationSeconds()); d > 0 {
		return d
	}

	return fallback
}

// GetPlayback implements Handler: everything a player needs, in one round
// trip.
func (s *Service) GetPlayback(
	ctx context.Context,
	req GetPlaybackRequest,
) (*GetPlaybackResponse, error) {
	started := time.Now()
	ctx, span := playback.Tracer.Start(ctx, "playback.assemble")
	defer span.End()

	videoID, who := req.Path.VideoID, viewer(ctx)
	meta, err := s.catalogue.Access(ctx, who, videoID)
	if err != nil {
		return nil, refusal(err, videoID)
	}
	set, err := s.catalogue.Renditions(ctx, videoID)
	if err != nil {
		return nil, refusal(err, videoID)
	}

	length := duration(meta, 0)
	resp := &GetPlaybackResponse{
		VideoID:         videoID,
		Renditions:      make([]GetPlaybackResponseRenditionsItem, 0, len(set.GetRenditions())),
		HlsManifestURL:  s.config.PublicBaseURL + "/playback/" + videoID.String() + "/manifest.m3u8",
		DashManifestURL: s.config.PublicBaseURL + "/playback/" + videoID.String() + "/manifest.mpd",
	}
	for _, r := range set.GetRenditions() {
		length = duration(meta, r.GetDurationSeconds())
		item := GetPlaybackResponseRenditionsItem{
			Profile: r.GetProfile(),
			Width:   r.GetWidth(),
			Height:  r.GetHeight(),
			BitrateBps: optional.Some(
				r.GetBitrateBps(),
			),
			VideoCodec: optional.Some(r.GetVideoCodec()),
		}
		if r.GetAudioCodec() != "" {
			item.AudioCodec = optional.Some(r.GetAudioCodec())
		}
		resp.Renditions = append(resp.Renditions, item)
	}
	resp.DurationSeconds = length

	ttl := s.config.URLTTL(length)
	resp.ExpiresAt = optional.Some(time.Now().Add(ttl).UTC())

	if meta != nil {
		resp.Title = optional.Some(meta.GetTitle())
		if ch, err := uuid.Parse(meta.GetChannelId()); err == nil {
			resp.ChannelID = optional.Some(ch)
		}
	}

	if captions := s.catalogue.Captions(ctx, videoID); len(captions) > 0 {
		items := make([]GetPlaybackResponseCaptionsItem, 0, len(captions))
		for _, c := range captions {
			u, err := s.blob.Presign(ctx, c.Key, blob.OpGet, ttl)
			if err != nil {
				continue
			}
			items = append(items, GetPlaybackResponseCaptionsItem{Language: c.Language, URL: u})
		}
		resp.Captions = optional.Some(items)
	}

	if who != nil {
		if p, err := s.store.Position(ctx, *who, videoID); err == nil {
			resp.ResumePosition = optional.Some(GetResumePositionResponse{
				PositionSeconds: p.Position, UpdatedAt: optional.Some(p.UpdatedAt),
			})
		}
	}

	s.metrics.StartupLatency.Record(ctx, time.Since(started).Seconds())

	return resp, nil
}

// GetHlsManifest implements Handler. Without a rendition it is the master
// playlist, each variant pointing back here; with one, that variant with
// every segment signed. Both are access-checked.
func (s *Service) GetHlsManifest(ctx context.Context, req GetHlsManifestRequest) (struct{}, error) {
	started := time.Now()
	ctx, span := playback.Tracer.Start(ctx, "playback.manifest.hls")
	defer span.End()

	videoID := req.Path.VideoID
	meta, err := s.catalogue.Access(ctx, viewer(ctx), videoID)
	if err != nil {
		return struct{}{}, refusal(err, videoID)
	}
	set, err := s.catalogue.Renditions(ctx, videoID)
	if err != nil {
		return struct{}{}, refusal(err, videoID)
	}

	master, err := s.catalogue.Text(ctx, videoID, set.GetJobId(), set.GetHlsManifestKey())
	if err != nil {
		return struct{}{}, err
	}

	profile := req.Raw.URL.Query().Get(services.RenditionQuery)
	if profile == "" {
		respond(ctx, "application/vnd.apple.mpegurl", []byte(services.RewriteMaster(master)))
		s.metrics.StartupLatency.Record(ctx, time.Since(started).Seconds())

		return struct{}{}, nil
	}

	var key string
	for _, r := range set.GetRenditions() {
		if r.GetProfile() == profile {
			key = r.GetObjectKey()
		}
	}
	if key == "" {
		return struct{}{}, apierr.NotFound("rendition", profile)
	}

	text, err := s.catalogue.Text(ctx, videoID, set.GetJobId(), key)
	if err != nil {
		return struct{}{}, err
	}
	prefix := blob.Keys.RenditionPrefix(videoID.String(), profile)
	length := duration(meta, set.GetRenditions()[0].GetDurationSeconds())
	signed, err := services.RewriteVariant(ctx, text, prefix, s.sign(s.config.URLTTL(length)))
	if err != nil {
		return struct{}{}, err
	}
	respond(ctx, "application/vnd.apple.mpegurl", []byte(signed))

	return struct{}{}, nil
}

// GetDashManifest implements Handler: the MPD with every URL signed.
func (s *Service) GetDashManifest(
	ctx context.Context,
	req GetDashManifestRequest,
) (struct{}, error) {
	started := time.Now()
	ctx, span := playback.Tracer.Start(ctx, "playback.manifest.dash")
	defer span.End()

	videoID := req.Path.VideoID
	meta, err := s.catalogue.Access(ctx, viewer(ctx), videoID)
	if err != nil {
		return struct{}{}, refusal(err, videoID)
	}
	set, err := s.catalogue.Renditions(ctx, videoID)
	if err != nil {
		return struct{}{}, refusal(err, videoID)
	}
	if set.GetDashManifestKey() == "" {
		return struct{}{}, apierr.Conflict("the video has no DASH manifest")
	}

	text, err := s.catalogue.Text(ctx, videoID, set.GetJobId(), set.GetDashManifestKey())
	if err != nil {
		return struct{}{}, err
	}
	length := duration(meta, set.GetRenditions()[0].GetDurationSeconds())
	signed, err := services.RewriteMPD(ctx, text, blob.Keys.Renditions(videoID.String()),
		s.sign(s.config.URLTTL(length)))
	if err != nil {
		return struct{}{}, err
	}
	respond(ctx, "application/dash+xml", []byte(signed))
	s.metrics.StartupLatency.Record(ctx, time.Since(started).Seconds())

	return struct{}{}, nil
}

// GetResumePosition implements Handler.
func (s *Service) GetResumePosition(
	ctx context.Context,
	req GetResumePositionRequest,
) (*GetResumePositionResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	p, err := s.store.Position(ctx, caller.UserID, req.Path.VideoID)
	if errors.Is(err, models.ErrNotFound) {
		return nil, apierr.NotFound("resume position", req.Path.VideoID)
	}
	if err != nil {
		return nil, err
	}

	return &GetResumePositionResponse{
		PositionSeconds: p.Position,
		UpdatedAt:       optional.Some(p.UpdatedAt),
	}, nil
}

// SetResumePosition implements Handler.
func (s *Service) SetResumePosition(
	ctx context.Context,
	req SetResumePositionRequest,
) (*GetResumePositionResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	p, err := s.store.SetPosition(ctx, models.ResumePosition{
		ViewerID: caller.UserID, VideoID: req.Path.VideoID,
		Position: req.Body.PositionSeconds, UpdatedAt: time.Now(),
	})
	if err != nil {
		return nil, err
	}

	return &GetResumePositionResponse{
		PositionSeconds: p.Position,
		UpdatedAt:       optional.Some(p.UpdatedAt),
	}, nil
}

// CreateSession implements Handler.
func (s *Service) CreateSession(
	ctx context.Context,
	req CreateSessionRequest,
) (*CreateSessionResponse, error) {
	body := req.Body
	who := viewer(ctx)
	clientID := body.ClientID.Or("")
	if who == nil && clientID == "" {
		return nil, apierr.Validation().Field("body", "clientId").
			Fail("missing", "Field required when the caller is anonymous")
	}

	meta, err := s.catalogue.Access(ctx, who, body.VideoID)
	if err != nil {
		return nil, refusal(err, body.VideoID)
	}

	n := services.NewSession{
		VideoID: body.VideoID, ViewerID: who, Duration: float64(meta.GetDurationSeconds()),
		Device: services.ParseDevice(string(body.Device.Or(CreateSessionBodyDeviceOther))),
		Start:  body.StartPositionSeconds.Or(0),
	}
	if who == nil {
		n.ClientID = clientID
	}
	if ch, err := uuid.Parse(meta.GetChannelId()); err == nil {
		n.ChannelID = &ch
	}

	rec, err := s.recorder.Open(ctx, n)
	if err != nil {
		return nil, err
	}

	return &CreateSessionResponse{
		Model:     sessionModel(rec.ID),
		VideoID:   rec.VideoID,
		Device:    optional.Some(CreateSessionResponseDevice(rec.Device)),
		StartedAt: rec.StartedAt,
		HeartbeatIntervalSeconds: optional.Some(
			int32(s.config.Heartbeat.IntervalSeconds),
		), //nolint:gosec // Small.
	}, nil
}

func sessionError(err error, id uuid.UUID) error {
	if errors.Is(err, models.ErrNotFound) || errors.Is(err, models.ErrEnded) {
		return apierr.NotFound("session", id)
	}

	return err
}

// EndSession implements Handler.
func (s *Service) EndSession(ctx context.Context, req EndSessionRequest) (struct{}, error) {
	return struct{}{}, sessionError(s.recorder.End(ctx, req.Path.ID), req.Path.ID)
}

// RecordHeartbeat implements Handler. It updates the session's live state,
// writes nothing to the database, and returns 202.
func (s *Service) RecordHeartbeat(
	ctx context.Context,
	req RecordHeartbeatRequest,
) (struct{}, error) {
	b := req.Body
	err := s.recorder.Heartbeat(ctx, req.Path.ID, services.Sample{
		Position: b.PositionSeconds,
		Rate:     b.PlaybackRate.Or(1),
		Quality:  b.Quality.Or(""),
		Buffering: b.Buffering.Or(
			false,
		),
		Paused:  b.Paused.Or(false),
		Dropped: b.DroppedFrames.Or(0),
	})

	return struct{}{}, sessionError(err, req.Path.ID)
}

func sessionModel(id uuid.UUID) schemas.Model { return schemas.Model{ID: id} }
