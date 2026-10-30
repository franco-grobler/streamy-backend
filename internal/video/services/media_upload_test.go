package services_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/video"
	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/services"
	"github.com/franco-grobler/streamy-backend/internal/video/videotest"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
)

// send PUTs data to an issued upload with the headers it names, as a
// client would, and returns the store's status.
func send(t *testing.T, u *models.PresignedUpload, data []byte) int {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), u.Method, u.URL, bytes.NewReader(data))
	require.NoError(t, err)
	for k, v := range u.Headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()

	return res.StatusCode
}

var jpeg = models.MediaUpload{ContentType: "image/jpeg", SizeBytes: 4}

// A custom thumbnail goes straight to the store at a fresh key under the
// video's prefix, and SetThumbnail selects it.
func TestThumbnailUploadRoundTrip(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)
	ctx := t.Context()

	u, err := e.Service.PresignThumbnailUpload(ctx, v.ID, jpeg)
	require.NoError(t, err)
	prefix := "images/videos/" + v.ID.String() + "/thumbnails/" + services.UploadedThumbnailPrefix
	assert.True(t, strings.HasPrefix(u.Key, prefix), u.Key)
	assert.True(t, strings.HasSuffix(u.Key, ".jpg"), u.Key)
	assert.Equal(t, "PUT", u.Method)
	assert.Equal(t, map[string]string{"Content-Type": "image/jpeg"}, u.Headers)
	assert.Equal(t, e.Clock.Now().Add(video.DefaultMediaUploadTTL), u.ExpiresAt)

	again, err := e.Service.PresignThumbnailUpload(ctx, v.ID, jpeg)
	require.NoError(t, err)
	assert.NotEqual(t, u.Key, again.Key, "an upload never overwrites another candidate")

	require.Equal(t, http.StatusOK, send(t, u, []byte("jpeg")))

	selected, err := e.Service.SetThumbnail(ctx, v.ID, u.Key)
	require.NoError(t, err)
	assert.Equal(t, models.ThumbnailUploaded, selected.Kind)
	assert.True(t, selected.Selected)
	assert.Equal(t, u.Key, get(t, e, v.ID).ThumbnailKey)
}

// A caption track goes straight to the store at the key derived for its
// language, and CreateCaption records it.
func TestCaptionUploadRoundTrip(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Published(t)
	ctx := t.Context()

	u, err := e.Service.PresignCaptionUpload(ctx, v.ID, "en-GB",
		models.MediaUpload{ContentType: "text/vtt", SizeBytes: 6})
	require.NoError(t, err)
	assert.Equal(
		t,
		blob.Keys.Caption(v.ID.String(), "en-gb"),
		u.Key,
		"the normalised tag names the key",
	)
	assert.Equal(t, map[string]string{"Content-Type": "text/vtt"}, u.Headers)

	require.Equal(t, http.StatusOK, send(t, u, []byte("WEBVTT")))

	c, err := e.Service.CreateCaption(
		ctx,
		v.ID,
		models.Caption{Language: "en-gb", ObjectKey: u.Key},
	)
	require.NoError(t, err)
	assert.Equal(t, "en-gb", c.Language)
}

func TestMediaUploadValidation(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)
	ctx := t.Context()

	invalid := func(t *testing.T, field string, err error) {
		t.Helper()
		var inv *models.InvalidError
		require.ErrorAs(t, err, &inv)
		assert.Equal(t, field, inv.Field)
	}

	_, err := e.Service.PresignThumbnailUpload(ctx, v.ID,
		models.MediaUpload{ContentType: "image/png", SizeBytes: 4})
	invalid(t, "contentType", err)
	_, err = e.Service.PresignThumbnailUpload(ctx, v.ID,
		models.MediaUpload{ContentType: "image/jpeg", SizeBytes: 0})
	invalid(t, "sizeBytes", err)
	_, err = e.Service.PresignThumbnailUpload(ctx, v.ID,
		models.MediaUpload{ContentType: "image/jpeg", SizeBytes: services.MaxThumbnailBytes + 1})
	invalid(t, "sizeBytes", err)
	_, err = e.Service.PresignThumbnailUpload(ctx, v.ID,
		models.MediaUpload{ContentType: "image/jpeg", SizeBytes: services.MaxThumbnailBytes})
	require.NoError(t, err, "the limit itself is allowed")

	vtt := models.MediaUpload{ContentType: "text/vtt", SizeBytes: 1}
	_, err = e.Service.PresignCaptionUpload(ctx, v.ID, "en_US", vtt)
	invalid(t, "language", err)
	_, err = e.Service.PresignCaptionUpload(ctx, v.ID, "en",
		models.MediaUpload{ContentType: "text/vtt", SizeBytes: services.MaxCaptionBytes + 1})
	invalid(t, "sizeBytes", err)
	_, err = e.Service.PresignCaptionUpload(ctx, v.ID, "en",
		models.MediaUpload{ContentType: "text/plain", SizeBytes: 1})
	invalid(t, "contentType", err)

	_, err = e.Service.PresignThumbnailUpload(ctx, uuid.NewV7(), jpeg)
	require.ErrorIs(t, err, models.ErrNotFound)
	_, err = e.Service.PresignCaptionUpload(ctx, uuid.NewV7(), "en", vtt)
	require.ErrorIs(t, err, models.ErrNotFound)

	// A deleted video takes no more uploads.
	require.NoError(t, e.Service.DeleteVideo(ctx, v.ID))
	_, err = e.Service.PresignThumbnailUpload(ctx, v.ID, jpeg)
	require.ErrorIs(t, err, models.ErrNotFound)
	_, err = e.Service.PresignCaptionUpload(ctx, v.ID, "en", vtt)
	require.ErrorIs(t, err, models.ErrNotFound)
}

// Size cannot be signed into a pre-signed PUT, and a store need not sign
// the type, so what landed is checked on confirmation; a file that fails
// is deleted.
func TestConfirmationRejectsWhatLanded(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Published(t)
	ctx := t.Context()
	id := v.ID.String()

	store := func(t *testing.T, key, contentType string, size int64) {
		t.Helper()
		_, err := e.Store.Put(ctx, key, bytes.NewReader(make([]byte, size)),
			blob.PutOptions{ContentType: contentType})
		require.NoError(t, err)
	}

	cases := map[string]struct {
		key, contentType string
		size             int64
		confirm          func(key string) error
	}{
		"caption of another type": {
			key: blob.Keys.Caption(id, "de"), contentType: "text/html", size: 6,
			confirm: func(key string) error {
				_, err := e.Service.CreateCaption(
					ctx,
					v.ID,
					models.Caption{Language: "de", ObjectKey: key},
				)
				return err
			},
		},
		"caption too large": {
			key: blob.Keys.Caption(
				id,
				"fr",
			),
			contentType: "text/vtt",
			size:        services.MaxCaptionBytes + 1,
			confirm: func(key string) error {
				_, err := e.Service.CreateCaption(
					ctx,
					v.ID,
					models.Caption{Language: "fr", ObjectKey: key},
				)
				return err
			},
		},
		"replacement too large": {
			key: blob.Keys.Caption(
				id,
				"it",
			),
			contentType: "text/vtt",
			size:        services.MaxCaptionBytes + 1,
			confirm: func(key string) error {
				_, err := e.Service.ReplaceCaption(
					ctx,
					v.ID,
					models.Caption{Language: "it", ObjectKey: key},
				)
				return err
			},
		},
		"thumbnail of another type": {
			key: blob.Keys.Thumbnail(id, "custom-png"), contentType: "image/png", size: 4,
			confirm: func(key string) error {
				_, err := e.Service.SetThumbnail(ctx, v.ID, key)
				return err
			},
		},
		"thumbnail too large": {
			key: blob.Keys.Thumbnail(id, "custom-big"), contentType: "image/jpeg",
			size: services.MaxThumbnailBytes + 1,
			confirm: func(key string) error {
				_, err := e.Service.SetThumbnail(ctx, v.ID, key)
				return err
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store(t, tc.key, tc.contentType, tc.size)

			var invalid *models.InvalidError
			require.ErrorAs(t, tc.confirm(tc.key), &invalid)
			assert.Equal(t, "objectKey", invalid.Field)

			_, err := e.Store.Stat(ctx, tc.key)
			require.ErrorIs(t, err, blob.ErrNotFound, "the rejected file is deleted")
		})
	}

	// The type's parameters do not matter, and a generated thumbnail is
	// transcode's and trusted whatever it is.
	store(t, blob.Keys.Caption(id, "es"), "text/vtt; charset=utf-8", 6)
	_, err := e.Service.CreateCaption(ctx, v.ID,
		models.Caption{Language: "es", ObjectKey: blob.Keys.Caption(id, "es")})
	require.NoError(t, err)
	store(t, blob.Keys.Thumbnail(id, "0"), "application/octet-stream", services.MaxThumbnailBytes+1)
	_, err = e.Service.SetThumbnail(ctx, v.ID, blob.Keys.Thumbnail(id, "0"))
	require.NoError(t, err)
}

// faultyStore fails the operations named and passes the rest through.
type faultyStore struct {
	blob.Store
	presign, del, stat error
}

func (f faultyStore) PresignPut(
	ctx context.Context,
	key, ct string,
	ttl time.Duration,
) (string, error) {
	if f.presign != nil {
		return "", f.presign
	}
	return f.Store.PresignPut(ctx, key, ct, ttl)
}

func (f faultyStore) Delete(ctx context.Context, key string) error {
	if f.del != nil {
		return f.del
	}
	return f.Store.Delete(ctx, key)
}

func (f faultyStore) Stat(ctx context.Context, key string) (blob.Object, error) {
	if f.stat != nil {
		return blob.Object{}, f.stat
	}
	return f.Store.Stat(ctx, key)
}

func serviceOver(
	t *testing.T,
	e *videotest.Env,
	store blob.Store,
	config video.Config,
) *services.Service {
	t.Helper()

	s, err := services.New(e.DB.DB, store,
		services.Ports{Users: e.Users, Transcode: e.Transcode}, config,
		services.WithClock(e.Clock.Now))
	require.NoError(t, err)

	return s
}

func TestMediaUploadStoreFailures(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Published(t)
	ctx := t.Context()
	down := errors.New("store down")

	s := serviceOver(t, e, faultyStore{Store: e.Store, presign: down}, e.Config)
	_, err := s.PresignThumbnailUpload(ctx, v.ID, jpeg)
	require.ErrorIs(t, err, down)

	s = serviceOver(t, e, faultyStore{Store: e.Store, stat: down}, e.Config)
	_, err = s.CreateCaption(ctx, v.ID,
		models.Caption{Language: "en", ObjectKey: blob.Keys.Caption(v.ID.String(), "en")})
	require.ErrorIs(t, err, down)

	// A rejected file that cannot be deleted is still rejected; the reaper
	// collects the orphan.
	key := blob.Keys.Thumbnail(v.ID.String(), "custom-x")
	_, err = e.Store.Put(
		ctx,
		key,
		strings.NewReader("<p>"),
		blob.PutOptions{ContentType: "text/html"},
	)
	require.NoError(t, err)
	s = serviceOver(t, e, faultyStore{Store: e.Store, del: down}, e.Config)
	_, err = s.SetThumbnail(ctx, v.ID, key)
	var invalid *models.InvalidError
	require.ErrorAs(t, err, &invalid)
	_, err = e.Store.Stat(ctx, key)
	require.NoError(t, err, "still there, for the reaper")
}

func TestMediaUploadTTLIsConfigurable(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)

	config := e.Config
	config.Media.UploadTTL = 2 * time.Minute
	s := serviceOver(t, e, e.Store, config)

	u, err := s.PresignThumbnailUpload(t.Context(), v.ID, jpeg)
	require.NoError(t, err)
	assert.Equal(t, e.Clock.Now().Add(2*time.Minute), u.ExpiresAt)
}
