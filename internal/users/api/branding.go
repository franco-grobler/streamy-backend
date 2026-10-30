package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"

	"github.com/franco-grobler/streamy-backend/internal/users"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
)

// DefaultUploadTTL is how long a branding upload URL is valid for when the
// configuration names no other lifetime.
const DefaultUploadTTL = 15 * time.Minute

// The largest branding images, by kind. The specification bounds sizeBytes
// by the larger; the smaller is checked here. Neither can be signed into a
// pre-signed PUT, so ReplaceBranding checks the stored object against them.
const (
	MaxAvatarBytes int64 = 6 << 20
	MaxBannerBytes int64 = 10 << 20
)

// imageTypes are the types a branding image may be stored as.
var imageTypes = []string{"image/jpeg", "image/png", "image/webp"}

// Option tunes a Service.
type Option func(*Service)

// WithUploadTTL sets how long a branding upload URL is valid for. A
// non-positive one keeps DefaultUploadTTL.
func WithUploadTTL(ttl time.Duration) Option {
	return func(s *Service) {
		if ttl > 0 {
			s.uploadTTL = ttl
		}
	}
}

func maxImageBytes(kind string) int64 {
	if kind == string(CreateBrandingUploadBodyKindAvatar) {
		return MaxAvatarBytes
	}

	return MaxBannerBytes
}

// CreateBrandingUpload implements Handler.
//
// It issues a URL the owner PUTs one image to, at the key
// blob.Keys.ChannelImage derives from the channel. The Content-Type is signed
// into the URL; the size cannot be, so it is checked here against the
// declared size and again on ReplaceBranding against the stored object.
func (s *Service) CreateBrandingUpload(
	ctx context.Context,
	req CreateBrandingUploadRequest,
) (*CreateBrandingUploadResponse, error) {
	if _, err := s.ownChannel(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	kind := string(req.Body.Kind)
	if limit := maxImageBytes(kind); req.Body.SizeBytes > limit {
		return nil, apierr.Validation().Field("body", "sizeBytes").
			Fail("too_large", "An image of this kind may be at most the limit", "limit", limit)
	}

	key := blob.Keys.ChannelImage(req.Path.ID.String(), kind)
	contentType := string(req.Body.ContentType)
	expires := time.Now().Add(s.uploadTTL).UTC()

	url, err := s.images.PresignPut(ctx, key, contentType, s.uploadTTL)
	if err != nil {
		return nil, fmt.Errorf("users: presign %s: %w", key, err)
	}

	return &CreateBrandingUploadResponse{
		Key:       key,
		URL:       url,
		Method:    CreateBrandingUploadResponseMethodPut,
		Headers:   map[string]string{"Content-Type": contentType},
		ExpiresAt: expires,
	}, nil
}

// checkImage confirms that an uploaded branding image is there, is an image,
// and is within its kind's limit. One that is not is deleted, so a rejected
// upload does not linger at the channel's key. It returns the failure's
// slug and message, or empty strings when the image is acceptable.
func (s *Service) checkImage(ctx context.Context, kind, key string) (string, string, error) {
	obj, err := s.images.Stat(ctx, key)
	if errors.Is(err, blob.ErrNotFound) {
		return "not_uploaded", "No image has been uploaded at this key", nil
	}
	if err != nil {
		return "", "", err
	}

	var slug, msg string
	switch {
	case !slices.Contains(imageTypes, obj.ContentType):
		slug, msg = "wrong_type", "The uploaded object is not a JPEG, PNG or WebP image"
	case obj.Size > maxImageBytes(kind):
		slug, msg = "too_large", "The uploaded image is larger than its kind allows"
	default:
		return "", "", nil
	}

	if err := s.images.Delete(ctx, key); err != nil {
		// An orphan costs storage and nothing else; the reaper finds it.
		users.Logger.WarnContext(ctx, "branding: could not delete a rejected image",
			"key", key, "error", err)
	}

	return slug, msg, nil
}
