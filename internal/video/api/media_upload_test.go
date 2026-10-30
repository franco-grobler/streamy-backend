package api_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/video"
	"github.com/franco-grobler/streamy-backend/internal/video/api"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
)

// sendTo PUTs data to an issued upload with the headers it names, as a
// client would.
func sendTo(t *testing.T, issued map[string]any, data []byte) int {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), issued["method"].(string),
		issued["url"].(string), bytes.NewReader(data))
	require.NoError(t, err)
	for k, v := range obj(t, issued["headers"]) {
		req.Header.Set(k, v.(string))
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()

	return res.StatusCode
}

// The creator's flow over HTTP: ask for URLs, PUT a thumbnail and a caption
// track straight to the store, confirm them, and see them on the video.
func TestMediaUploadsOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	v, _ := h.createVideo(t, token, 4)
	id := v["id"].(string)

	res := h.do(t, http.MethodPost, "/videos/"+id+"/thumbnails/uploads", token,
		map[string]any{"contentType": "image/jpeg", "sizeBytes": 4})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))
	thumb := res.body
	assert.True(t, strings.HasPrefix(thumb["key"].(string),
		"images/videos/"+id+"/thumbnails/custom-"), thumb["key"])
	assert.Equal(t, "PUT", thumb["method"])
	assert.Equal(t, map[string]any{"Content-Type": "image/jpeg"}, thumb["headers"])
	expires, err := time.Parse(time.RFC3339, thumb["expiresAt"].(string))
	require.NoError(t, err)
	assert.Equal(t, h.Clock.Now().Add(video.DefaultMediaUploadTTL), expires.UTC())

	wrong := map[string]any{
		"url": thumb["url"], "method": "PUT",
		"headers": map[string]any{"Content-Type": "image/png"},
	}
	assert.Equal(t, http.StatusForbidden, sendTo(t, wrong, []byte("png")), "the type is signed")
	require.Equal(t, http.StatusOK, sendTo(t, thumb, []byte("jpeg")))

	res = h.do(t, http.MethodPut, "/videos/"+id+"/thumbnail", token,
		map[string]any{"objectKey": thumb["key"]})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "uploaded", res.body["kind"])
	assert.Equal(t, true, res.body["selected"])

	res = h.do(t, http.MethodPost, "/videos/"+id+"/captions/uploads", token,
		map[string]any{"language": "pt-BR", "contentType": "text/vtt", "sizeBytes": 6})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))
	caption := res.body
	assert.Equal(t, blob.Keys.Caption(id, "pt-br"), caption["key"])
	require.Equal(t, http.StatusOK, sendTo(t, caption, []byte("WEBVTT")))

	res = h.do(t, http.MethodPost, "/videos/"+id+"/captions", token,
		map[string]any{"language": "pt-BR", "objectKey": caption["key"]})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))

	res = h.do(t, http.MethodGet, "/videos/"+id+"/captions", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	items := list(t, res.body["items"])
	require.Len(t, items, 1)
	assert.Equal(t, "pt-br", obj(t, items[0])["language"])

	// A replacement goes to the same key, and is confirmed with PUT.
	res = h.do(t, http.MethodPost, "/videos/"+id+"/captions/uploads", token,
		map[string]any{"language": "pt-br", "contentType": "text/vtt", "sizeBytes": 9})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))
	require.Equal(t, http.StatusOK, sendTo(t, res.body, []byte("WEBVTT\n\n1")))
	res = h.do(t, http.MethodPut, "/videos/"+id+"/captions/pt-br", token,
		map[string]any{"objectKey": caption["key"], "label": "Português"})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
}

func TestMediaUploadRequestsOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	other, _ := h.creator()
	v, _ := h.createVideo(t, token, 4)
	id := v["id"].(string)
	gone, _ := h.createVideo(t, token, 4)
	goneID := gone["id"].(string)
	require.Equal(t, http.StatusAccepted,
		h.do(t, http.MethodDelete, "/videos/"+goneID, token, nil).status)

	thumb := map[string]any{"contentType": "image/jpeg", "sizeBytes": 1024}
	caption := map[string]any{"language": "en", "contentType": "text/vtt", "sizeBytes": 1024}

	cases := map[string]struct {
		path, token string
		body        any
		want        int
	}{
		"thumbnail": {
			path:  id + "/thumbnails/uploads",
			token: token,
			body:  thumb,
			want:  http.StatusCreated,
		},
		"thumbnail at the limit": {
			path:  id + "/thumbnails/uploads",
			token: token,
			body:  map[string]any{"contentType": "image/jpeg", "sizeBytes": 2 << 20},
			want:  http.StatusCreated,
		},
		"thumbnail too large": {
			path:  id + "/thumbnails/uploads",
			token: token,
			body:  map[string]any{"contentType": "image/jpeg", "sizeBytes": 2<<20 + 1},
			want:  http.StatusUnprocessableEntity,
		},
		"thumbnail empty": {
			path:  id + "/thumbnails/uploads",
			token: token,
			body:  map[string]any{"contentType": "image/jpeg", "sizeBytes": 0},
			want:  http.StatusUnprocessableEntity,
		},
		"thumbnail as png": {
			path:  id + "/thumbnails/uploads",
			token: token,
			body:  map[string]any{"contentType": "image/png", "sizeBytes": 1},
			want:  http.StatusUnprocessableEntity,
		},
		"thumbnail anonymous": {
			path: id + "/thumbnails/uploads",
			body: thumb,
			want: http.StatusUnauthorized,
		},
		"thumbnail not the owner": {
			path:  id + "/thumbnails/uploads",
			token: other,
			body:  thumb,
			want:  http.StatusForbidden,
		},
		"thumbnail unknown video": {
			path:  uuid.NewV7().String() + "/thumbnails/uploads",
			token: token,
			body:  thumb,
			want:  http.StatusNotFound,
		},
		"thumbnail deleted video": {
			path:  goneID + "/thumbnails/uploads",
			token: token,
			body:  thumb,
			want:  http.StatusNotFound,
		},
		"caption": {
			path:  id + "/captions/uploads",
			token: token,
			body:  caption,
			want:  http.StatusCreated,
		},
		"caption at the limit": {
			path:  id + "/captions/uploads",
			token: token,
			body: map[string]any{
				"language":    "en",
				"contentType": "text/vtt",
				"sizeBytes":   1 << 20,
			},
			want: http.StatusCreated,
		},
		"caption too large": {
			path:  id + "/captions/uploads",
			token: token,
			body: map[string]any{
				"language":    "en",
				"contentType": "text/vtt",
				"sizeBytes":   1<<20 + 1,
			},
			want: http.StatusUnprocessableEntity,
		},
		"caption as srt": {
			path:  id + "/captions/uploads",
			token: token,
			body: map[string]any{
				"language":    "en",
				"contentType": "application/x-subrip",
				"sizeBytes":   1,
			},
			want: http.StatusUnprocessableEntity,
		},
		"caption without language": {
			path:  id + "/captions/uploads",
			token: token,
			body:  map[string]any{"contentType": "text/vtt", "sizeBytes": 1},
			want:  http.StatusUnprocessableEntity,
		},
		"caption bad language": {
			path:  id + "/captions/uploads",
			token: token,
			body:  map[string]any{"language": "en_US", "contentType": "text/vtt", "sizeBytes": 1},
			want:  http.StatusUnprocessableEntity,
		},
		"caption anonymous": {
			path: id + "/captions/uploads",
			body: caption,
			want: http.StatusUnauthorized,
		},
		"caption not the owner": {
			path:  id + "/captions/uploads",
			token: other,
			body:  caption,
			want:  http.StatusForbidden,
		},
		"caption by a viewer": {
			path:  id + "/captions/uploads",
			token: h.viewer(),
			body:  caption,
			want:  http.StatusForbidden,
		},
		"caption unknown video": {
			path:  uuid.NewV7().String() + "/captions/uploads",
			token: token,
			body:  caption,
			want:  http.StatusNotFound,
		},
		"caption deleted video": {
			path:  goneID + "/captions/uploads",
			token: token,
			body:  caption,
			want:  http.StatusNotFound,
		},
		"video is not an uuid": {
			path:  "nope/captions/uploads",
			token: token,
			body:  caption,
			want:  http.StatusUnprocessableEntity,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res := h.do(t, http.MethodPost, "/videos/"+tc.path, tc.token, tc.body)
			assert.Equal(t, tc.want, res.status, string(res.raw))
		})
	}
}

// What landed is checked when the upload is confirmed, since its size could
// not be signed into the URL.
func TestConfirmingAnOversizeUploadOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	v, _ := h.createVideo(t, token, 4)
	id := v["id"].(string)

	res := h.do(t, http.MethodPost, "/videos/"+id+"/thumbnails/uploads", token,
		map[string]any{"contentType": "image/jpeg", "sizeBytes": 1})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))
	key := res.body["key"].(string)
	require.Equal(
		t,
		http.StatusOK,
		sendTo(t, res.body, make([]byte, 2<<20+1)),
		"the store cannot refuse it",
	)

	res = h.do(
		t,
		http.MethodPut,
		"/videos/"+id+"/thumbnail",
		token,
		map[string]any{"objectKey": key},
	)
	assert.Equal(t, http.StatusUnprocessableEntity, res.status, string(res.raw))
	_, err := h.Store.Stat(t.Context(), key)
	require.ErrorIs(t, err, blob.ErrNotFound, "and is deleted")
}

// Handler methods reached without a caller answer 401.
func TestMediaUploadsRequireACaller(t *testing.T) {
	h := newHarness(t)
	s := api.NewService(h.Service, h.Store.PublicURL)

	_, err := s.CreateThumbnailUpload(t.Context(), api.CreateThumbnailUploadRequest{})
	assertStatus(t, http.StatusUnauthorized, err)
	_, err = s.CreateCaptionUpload(t.Context(), api.CreateCaptionUploadRequest{})
	assertStatus(t, http.StatusUnauthorized, err)
}
