package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"
	"github.com/franco-grobler/go-api-gen/runtime/validate"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
)

// defaultLimit is the page size when a listing names none.
const defaultLimit = 20

var _ Handler = (*Service)(nil)

// Service implements the generated Handler over the module's service.
// Requests reach it decoded and validated against cmd/video/api.yaml.
type Service struct {
	videos models.VideoService
	// publicURL turns an images/ key into its unsigned URL.
	publicURL func(key string) string
}

// NewService returns the handler. publicURL is normally the store's
// PublicURL.
func NewService(videos models.VideoService, publicURL func(key string) string) *Service {
	return &Service{videos: videos, publicURL: publicURL}
}

// problem turns a domain error into the response the specification
// documents. Anything unrecognised is returned as it is, and becomes a 500
// with its detail withheld.
func problem(err error, resource string, id any) error {
	var (
		conflict   *models.ConflictError
		transition *models.IllegalTransitionError
		invalid    *models.InvalidError
	)

	switch {
	case errors.Is(err, models.ErrNotFound):
		return apierr.NotFound(resource, id)
	case errors.Is(err, models.ErrNoChannel):
		return apierr.Forbidden("create a channel before uploading a video")
	case errors.Is(err, models.ErrForbidden):
		return apierr.Forbidden("the caller does not own this %s", resource)
	case errors.Is(err, models.ErrUnavailable):
		return apierr.New(http.StatusServiceUnavailable, "unavailable", "Service unavailable").
			WithDetail("a module this request depends on could not be reached")
	case errors.As(err, &conflict):
		return apierr.Conflict("%s", conflict.Reason)
	case errors.As(err, &transition):
		return apierr.Conflict("%s", transition.Error())
	case errors.As(err, &invalid):
		return apierr.Validation().
			Field(validate.Body, invalid.Field).
			Fail("value_error", invalid.Reason)
	}

	return err
}

// viewer is the signed-in caller, or nil for an anonymous one.
func viewer(ctx context.Context) *uuid.UUID {
	if c, ok := authn.FromContext(ctx); ok {
		return &c.UserID
	}

	return nil
}

// owned loads a video the caller must own.
func (s *Service) owned(ctx context.Context, id uuid.UUID) (*models.Video, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	v, err := s.videos.GetVideo(ctx, id)
	if err != nil {
		return nil, problem(err, "video", id)
	}
	if !v.OwnedBy(caller.UserID) {
		return nil, apierr.Forbidden("the caller does not own this video")
	}

	return v, nil
}

// visible loads a video the caller may see. One they may not is reported
// as absent, so the response does not confirm that it exists. One that
// restricted mode hides from them is refused with 403 and the type
// age_restricted instead: it is listed for everyone else, anonymous viewers
// included, so its existence is no secret, and the refusal tells a client
// why, and that the caller's own setting can lift it.
func (s *Service) visible(ctx context.Context, id uuid.UUID) (*models.Video, error) {
	v, err := s.videos.GetVideo(ctx, id)
	if err != nil {
		return nil, problem(err, "video", id)
	}
	who := viewer(ctx)
	if !v.VisibleTo(who) {
		return nil, apierr.NotFound("video", id)
	}
	if v.RestrictedFor(who) && s.videos.RestrictedMode(ctx, *who) {
		return nil, ageRestricted(id)
	}

	return v, nil
}

// slugAgeRestricted is the problem type of a video refused because it is
// age-restricted and the caller's restricted mode is on.
const slugAgeRestricted = "age_restricted"

// ageRestricted is the refusal of a video that restricted mode hides. The
// detail does not claim the viewer turned restricted mode on: when users
// cannot say, restricted mode applies anyway, and telling that viewer their
// setting is on would point them at a setting that may well be off.
func ageRestricted(id uuid.UUID) error {
	return apierr.New(http.StatusForbidden, slugAgeRestricted, "Age-restricted video").
		WithDetail(ageRestrictedDetail, id)
}

// ageRestrictedDetail is the refusal's detail; playback words its own the
// same way.
const ageRestrictedDetail = "video %s is age-restricted, and restricted mode applies to " +
	"this viewer: it is on, or whether it is on could not be checked"

// ownedUpload loads a session the caller must own.
func (s *Service) ownedUpload(ctx context.Context, id uuid.UUID) error {
	caller, err := authn.Require(ctx)
	if err != nil {
		return err
	}

	up, err := s.videos.FindUpload(ctx, id)
	if err != nil {
		return problem(err, "upload", id)
	}
	if up.OwnerID != caller.UserID {
		return apierr.Forbidden("the caller does not own this upload session")
	}

	return nil
}

// CreateVideo implements Handler.
func (s *Service) CreateVideo(
	ctx context.Context,
	req CreateVideoRequest,
) (*CreateVideoResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	b := req.Body
	v, up, err := s.videos.CreateVideo(ctx, caller.UserID, models.NewVideo{
		Title:         b.Title,
		Description:   b.Description.Or(""),
		CategoryID:    b.CategoryID.Ptr(),
		Tags:          b.Tags.Or(nil),
		AgeRestricted: b.AgeRestricted.Or(false),
		Filename:      b.Filename,
		SizeBytes:     b.SizeBytes,
		ContentType:   b.ContentType.Or(""),
	})
	if err != nil {
		return nil, problem(err, "video", "")
	}

	return &CreateVideoResponse{Video: s.toVideo(v), Upload: toUpload(up)}, nil
}

// encodeCursor makes the opaque cursor for the page after id.
func encodeCursor(id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(id.String()))
}

func decodeCursor(cursor string) (*uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err == nil {
		if id, err := uuid.Parse(string(raw)); err == nil {
			return &id, nil
		}
	}

	return nil, apierr.Validation().Field(validate.Query, "cursor").
		Fail("value_error", "the cursor is not one this API issued")
}

// ListVideos implements Handler. Newest first.
func (s *Service) ListVideos(
	ctx context.Context,
	req ListVideosRequest,
) (*ListVideosResponse, error) {
	q := req.Query
	filter := models.VideoFilter{
		ChannelID:  q.ChannelID.Ptr(),
		CategoryID: q.CategoryID.Ptr(),
		Limit:      int(q.Limit.Or(defaultLimit)),
		Viewer:     viewer(ctx),
	}
	if st, ok := q.Status.Get(); ok {
		status := models.Status(st)
		filter.Status = &status
	}
	if cursor, ok := q.Cursor.Get(); ok {
		after, err := decodeCursor(cursor)
		if err != nil {
			return nil, err
		}
		filter.After = after
	}

	videos, more, err := s.videos.ListVideos(ctx, filter)
	if err != nil {
		return nil, err
	}

	res := &ListVideosResponse{Items: make([]GetVideoResponse, 0, len(videos))}
	for _, v := range videos {
		res.Items = append(res.Items, s.toVideo(v))
	}
	if more {
		res.NextCursor = optional.Some(encodeCursor(videos[len(videos)-1].ID))
	}

	return res, nil
}

// GetVideo implements Handler.
func (s *Service) GetVideo(ctx context.Context, req GetVideoRequest) (*GetVideoResponse, error) {
	v, err := s.visible(ctx, req.Path.ID)
	if err != nil {
		return nil, err
	}

	res := s.toVideo(v)
	return &res, nil
}

// UpdateVideo implements Handler.
func (s *Service) UpdateVideo(
	ctx context.Context,
	req UpdateVideoRequest,
) (*GetVideoResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	b := req.Body
	v, err := s.videos.UpdateVideo(ctx, req.Path.ID, models.VideoPatch{
		Title:         b.Title.Ptr(),
		Description:   b.Description.Ptr(),
		CategoryID:    b.CategoryID.Ptr(),
		Tags:          b.Tags.Ptr(),
		AgeRestricted: b.AgeRestricted.Ptr(),
	})
	if err != nil {
		return nil, problem(err, "video", req.Path.ID)
	}

	res := s.toVideo(v)
	return &res, nil
}

// DeleteVideo implements Handler.
func (s *Service) DeleteVideo(ctx context.Context, req DeleteVideoRequest) (struct{}, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return struct{}{}, err
	}

	if err := s.videos.DeleteVideo(ctx, req.Path.ID); err != nil {
		return struct{}{}, problem(err, "video", req.Path.ID)
	}

	return struct{}{}, nil
}

// PublishVideo implements Handler.
func (s *Service) PublishVideo(
	ctx context.Context,
	req PublishVideoRequest,
) (*GetVideoResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	// No body, a literal null and {} alike publish as soon as the video is
	// ready, keeping its visibility (a private draft becomes public).
	body := req.Body.Or(PublishVideoBody{})
	pub := models.PublishRequest{ScheduledAt: body.ScheduledAt.Ptr()}
	if vis, ok := body.Visibility.Get(); ok {
		visibility := models.Visibility(vis)
		pub.Visibility = &visibility
	}

	v, err := s.videos.PublishVideo(ctx, req.Path.ID, pub)
	if err != nil {
		return nil, problem(err, "video", req.Path.ID)
	}

	res := s.toVideo(v)
	return &res, nil
}

// SetVisibility implements Handler.
func (s *Service) SetVisibility(
	ctx context.Context,
	req SetVisibilityRequest,
) (*GetVideoResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	v, err := s.videos.SetVisibility(ctx, req.Path.ID, models.Visibility(req.Body.Visibility))
	if err != nil {
		return nil, problem(err, "video", req.Path.ID)
	}

	res := s.toVideo(v)
	return &res, nil
}

// GetVideoTranscodeStatus implements Handler.
func (s *Service) GetVideoTranscodeStatus(
	ctx context.Context,
	req GetVideoTranscodeStatusRequest,
) (*GetVideoTranscodeStatusResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	job, err := s.videos.TranscodeStatus(ctx, req.Path.ID)
	if err != nil {
		return nil, problem(err, "transcode job for video", req.Path.ID)
	}

	return toTranscodeStatus(req.Path.ID, job), nil
}

// ListThumbnails implements Handler.
func (s *Service) ListThumbnails(
	ctx context.Context,
	req ListThumbnailsRequest,
) (*ListThumbnailsResponse, error) {
	if _, err := s.visible(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	thumbs, err := s.videos.ListThumbnails(ctx, req.Path.ID)
	if err != nil {
		return nil, err
	}

	res := &ListThumbnailsResponse{Items: make([]SetThumbnailResponse, 0, len(thumbs))}
	for _, t := range thumbs {
		res.Items = append(res.Items, toThumbnail(t))
	}

	return res, nil
}

// CreateThumbnailUpload implements Handler.
func (s *Service) CreateThumbnailUpload(
	ctx context.Context,
	req CreateThumbnailUploadRequest,
) (*CreateThumbnailUploadResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	u, err := s.videos.PresignThumbnailUpload(ctx, req.Path.ID, models.MediaUpload{
		ContentType: string(req.Body.ContentType),
		SizeBytes:   req.Body.SizeBytes,
	})
	if err != nil {
		return nil, problem(err, "video", req.Path.ID)
	}

	return toPresignedUpload(u), nil
}

// SetThumbnail implements Handler.
func (s *Service) SetThumbnail(
	ctx context.Context,
	req SetThumbnailRequest,
) (*SetThumbnailResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	t, err := s.videos.SetThumbnail(ctx, req.Path.ID, req.Body.ObjectKey)
	if err != nil {
		return nil, problem(err, "video", req.Path.ID)
	}

	res := toThumbnail(t)
	return &res, nil
}

// DeleteThumbnail implements Handler.
func (s *Service) DeleteThumbnail(
	ctx context.Context,
	req DeleteThumbnailRequest,
) (*SetThumbnailResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	t, err := s.videos.ResetThumbnail(ctx, req.Path.ID)
	if err != nil {
		return nil, problem(err, "generated thumbnail for video", req.Path.ID)
	}

	res := toThumbnail(t)
	return &res, nil
}

// ListCaptions implements Handler.
func (s *Service) ListCaptions(
	ctx context.Context,
	req ListCaptionsRequest,
) (*ListCaptionsResponse, error) {
	if _, err := s.visible(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	captions, err := s.videos.ListCaptions(ctx, req.Path.ID)
	if err != nil {
		return nil, err
	}

	res := &ListCaptionsResponse{Items: make([]CreateCaptionResponse, 0, len(captions))}
	for _, c := range captions {
		res.Items = append(res.Items, toCaption(c))
	}

	return res, nil
}

// CreateCaptionUpload implements Handler.
func (s *Service) CreateCaptionUpload(
	ctx context.Context,
	req CreateCaptionUploadRequest,
) (*CreateThumbnailUploadResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	u, err := s.videos.PresignCaptionUpload(ctx, req.Path.ID, req.Body.Language, models.MediaUpload{
		ContentType: string(req.Body.ContentType),
		SizeBytes:   req.Body.SizeBytes,
	})
	if err != nil {
		return nil, problem(err, "video", req.Path.ID)
	}

	return toPresignedUpload(u), nil
}

// CreateCaption implements Handler.
func (s *Service) CreateCaption(
	ctx context.Context,
	req CreateCaptionRequest,
) (*CreateCaptionResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	c, err := s.videos.CreateCaption(ctx, req.Path.ID, models.Caption{
		Language:  req.Body.Language,
		Label:     req.Body.Label.Or(""),
		ObjectKey: req.Body.ObjectKey,
	})
	if err != nil {
		return nil, problem(err, "video", req.Path.ID)
	}

	res := toCaption(c)
	return &res, nil
}

// ReplaceCaption implements Handler.
func (s *Service) ReplaceCaption(
	ctx context.Context,
	req ReplaceCaptionRequest,
) (*CreateCaptionResponse, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	c, err := s.videos.ReplaceCaption(ctx, req.Path.ID, models.Caption{
		Language:  req.Path.Lang,
		Label:     req.Body.Label.Or(""),
		ObjectKey: req.Body.ObjectKey,
	})
	if err != nil {
		return nil, problem(err, "caption track", req.Path.Lang)
	}

	res := toCaption(c)
	return &res, nil
}

// DeleteCaption implements Handler.
func (s *Service) DeleteCaption(ctx context.Context, req DeleteCaptionRequest) (struct{}, error) {
	if _, err := s.owned(ctx, req.Path.ID); err != nil {
		return struct{}{}, err
	}

	if err := s.videos.DeleteCaption(ctx, req.Path.ID, req.Path.Lang); err != nil {
		return struct{}{}, problem(err, "caption track", req.Path.Lang)
	}

	return struct{}{}, nil
}

// ListCategories implements Handler.
func (s *Service) ListCategories(
	ctx context.Context,
	_ ListCategoriesRequest,
) (*ListCategoriesResponse, error) {
	categories, err := s.videos.ListCategories(ctx)
	if err != nil {
		return nil, err
	}

	res := &ListCategoriesResponse{
		Items: make([]ListCategoriesResponseItemsItem, 0, len(categories)),
	}
	for _, c := range categories {
		item := ListCategoriesResponseItemsItem{Name: c.Name, Slug: c.Slug}
		item.ID = c.ID
		res.Items = append(res.Items, item)
	}

	return res, nil
}

// CreateUpload implements Handler.
func (s *Service) CreateUpload(
	ctx context.Context,
	req CreateUploadRequest,
) (*CreateUploadResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	up, err := s.videos.CreateUpload(ctx, caller.UserID, models.NewUpload{
		VideoID:     req.Body.VideoID,
		SizeBytes:   req.Body.SizeBytes,
		ContentType: req.Body.ContentType.Or(""),
		PartCount:   int(req.Body.PartCount.Or(0)),
	})
	if err != nil {
		return nil, problem(err, "video", req.Body.VideoID)
	}

	res := toUpload(up)
	return &res, nil
}

// GetUpload implements Handler.
func (s *Service) GetUpload(
	ctx context.Context,
	req GetUploadRequest,
) (*CreateUploadResponse, error) {
	if err := s.ownedUpload(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	up, err := s.videos.GetUpload(ctx, req.Path.ID)
	if err != nil {
		return nil, problem(err, "upload", req.Path.ID)
	}

	res := toUpload(up)
	return &res, nil
}

// AbortUpload implements Handler.
func (s *Service) AbortUpload(ctx context.Context, req AbortUploadRequest) (struct{}, error) {
	if err := s.ownedUpload(ctx, req.Path.ID); err != nil {
		return struct{}{}, err
	}

	if err := s.videos.AbortUpload(ctx, req.Path.ID); err != nil {
		return struct{}{}, problem(err, "upload", req.Path.ID)
	}

	return struct{}{}, nil
}

// CreateUploadParts implements Handler.
func (s *Service) CreateUploadParts(
	ctx context.Context,
	req CreateUploadPartsRequest,
) (*CreateUploadPartsResponse, error) {
	if err := s.ownedUpload(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	numbers := make([]int, len(req.Body.PartNumbers))
	for i, n := range req.Body.PartNumbers {
		numbers[i] = int(n)
	}

	parts, err := s.videos.PresignParts(ctx, req.Path.ID, numbers)
	if err != nil {
		return nil, problem(err, "upload", req.Path.ID)
	}

	return &CreateUploadPartsResponse{Parts: toPresigned(parts)}, nil
}

// CompleteUpload implements Handler.
func (s *Service) CompleteUpload(
	ctx context.Context,
	req CompleteUploadRequest,
) (*CompleteUploadResponse, error) {
	if err := s.ownedUpload(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	parts := make([]models.Part, len(req.Body.Parts))
	for i, p := range req.Body.Parts {
		parts[i] = models.Part{Number: int(p.PartNumber), ETag: p.Etag}
	}

	v, up, err := s.videos.CompleteUpload(ctx, req.Path.ID, parts)
	if err != nil {
		return nil, problem(err, "upload", req.Path.ID)
	}

	return &CompleteUploadResponse{Video: s.toVideo(v), Upload: toUpload(up)}, nil
}
