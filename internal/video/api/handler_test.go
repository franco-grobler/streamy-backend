package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/video/api"
	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/videotest"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

// tokens maps test bearer tokens to users. It is the Verifier behind a real
// authn.Authenticator, so token handling is the production path.
type tokens map[string]uuid.UUID

func (t tokens) VerifyToken(token string) (*jwt.Claims, error) {
	id, ok := t[token]
	if !ok {
		return nil, errors.New("unknown token")
	}

	claims := &jwt.Claims{Type: jwt.Access}
	claims.Subject = id.String()

	return claims, nil
}

type harness struct {
	*videotest.Env
	server *httptest.Server
	tokens tokens
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	e := videotest.New(t)
	h := &harness{Env: e, tokens: tokens{}}
	h.server = httptest.NewServer(
		api.NewServer(api.NewService(e.Service, e.Store.PublicURL), authn.New(h.tokens, "")),
	)
	t.Cleanup(h.server.Close)

	return h
}

// creator returns a token for a user who has a channel.
func (h *harness) creator() (string, uuid.UUID) {
	id := uuid.NewV7()
	h.Users.Give(id)
	token := "token-" + id.String()
	h.tokens[token] = id

	return token, id
}

// viewer returns a token for a user with no channel.
func (h *harness) viewer() string {
	token := "viewer-" + uuid.NewV7().String()
	h.tokens[token] = uuid.NewV7()

	return token
}

type response struct {
	status int
	body   map[string]any
	raw    []byte
}

func (h *harness) do(t *testing.T, method, path, token string, body any) response {
	t.Helper()

	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(b)
	default:
		data, err := json.Marshal(b)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	}

	req, err := http.NewRequest(method, h.server.URL+path, reader)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()

	out := response{status: res.StatusCode}
	out.raw, err = io.ReadAll(res.Body)
	require.NoError(t, err)
	if len(out.raw) > 0 && out.raw[0] == '{' {
		require.NoError(t, json.Unmarshal(out.raw, &out.body))
	}

	return out
}

func obj(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	require.True(t, ok, "%v is not an object", v)
	return m
}

func list(t *testing.T, v any) []any {
	t.Helper()
	l, ok := v.([]any)
	require.True(t, ok, "%v is not an array", v)
	return l
}

// createVideo creates a draft over HTTP and returns the video and session.
func (h *harness) createVideo(
	t *testing.T,
	token string,
	size int,
) (map[string]any, map[string]any) {
	t.Helper()

	res := h.do(t, http.MethodPost, "/videos", token, map[string]any{
		"title": "Cats", "filename": "cats.mp4", "sizeBytes": size, "tags": []string{"cats"},
		"categoryId": "01928000-0000-7000-8000-000000000003",
	})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))

	return obj(t, res.body["video"]), obj(t, res.body["upload"])
}

// putParts sends data to the pre-signed URLs and returns the manifest.
func putParts(t *testing.T, upload map[string]any, data []byte) []map[string]any {
	t.Helper()

	partSize := int(upload["partSizeBytes"].(float64))
	var parts []map[string]any
	for _, p := range list(t, upload["parts"]) {
		part := obj(t, p)
		n := int(part["partNumber"].(float64))
		start, end := (n-1)*partSize, min(n*partSize, len(data))

		req, err := http.NewRequest(
			http.MethodPut,
			part["url"].(string),
			bytes.NewReader(data[start:end]),
		)
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)

		parts = append(parts, map[string]any{"partNumber": n, "etag": res.Header.Get("ETag")})
	}

	return parts
}

// The creator's whole journey over HTTP: create, upload to the store,
// complete, encode, publish, and be seen.
func TestCreatorJourney(t *testing.T) {
	h := newHarness(t)
	token, owner := h.creator()
	data := []byte("0123456789ab")

	video, upload := h.createVideo(t, token, len(data))
	id := video["id"].(string)
	assert.Equal(t, "uploading", video["status"])
	assert.Equal(t, "private", video["visibility"])
	assert.Equal(t, id, upload["videoId"])
	assert.Equal(t, "open", upload["status"])

	parts := putParts(t, upload, data)

	res := h.do(t, http.MethodGet, "/uploads/"+upload["id"].(string), token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, list(t, res.body["receivedParts"]), 3)

	res = h.do(t, http.MethodPost, "/uploads/"+upload["id"].(string)+"/complete", token,
		map[string]any{"parts": parts})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "uploaded", obj(t, res.body["video"])["status"])
	assert.Equal(t, "completed", obj(t, res.body["upload"])["status"])
	assert.Equal(t, blob.Keys.Source(id), obj(t, res.body["upload"])["objectKey"])
	assert.Len(t, h.Events(t, videocontract.SubjectUploadCompleted), 1)

	// Ask to publish before the encode is done; with no body that means
	// "as soon as ready".
	res = h.do(t, http.MethodPost, "/videos/"+id+"/publish", token, nil)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "uploaded", res.body["status"])

	videoID := uuid.MustParse(id)
	h.Transcode.SetJob(videoID, &transcodecontract.JobStatus{
		JobId: uuid.NewV7().
			String(),
		VideoId:   id,
		State:     transcodecontract.JobState_JOB_STATE_ENCODING,
		Progress:  0.5,
		Attempts:  1,
		StartedAt: timestamppb.New(h.Clock.Now()),
	})
	res = h.do(t, http.MethodGet, "/videos/"+id+"/transcode", token, nil)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "encoding", res.body["state"])
	assert.InDelta(t, 0.5, res.body["progress"], 0.001)
	assert.NotEmpty(t, res.body["jobId"])
	assert.NotEmpty(t, res.body["startedAt"])

	// Before publication a stranger cannot see it.
	assert.Equal(t, http.StatusNotFound, h.do(t, http.MethodGet, "/videos/"+id, "", nil).status)
	assert.Equal(t, http.StatusOK, h.do(t, http.MethodGet, "/videos/"+id, token, nil).status,
		"the owner can")

	_, err := blobPut(h, blob.Keys.Thumbnail(id, "0"))
	require.NoError(t, err)
	videotest.Apply(
		t,
		h.Env,
		transcodecontract.SubjectJobCompleted,
		&transcodecontract.TranscodeJobCompleted{
			VideoId: id, DurationSeconds: 61,
		},
		h.Service.OnJobCompleted,
	)

	res = h.do(t, http.MethodGet, "/videos/"+id, "", nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "published", res.body["status"])
	assert.Equal(t, "public", res.body["visibility"])
	assert.Equal(t, float64(61), res.body["durationSeconds"])
	assert.Equal(t, h.Store.PublicURL(blob.Keys.Thumbnail(id, "0")), res.body["thumbnailUrl"])
	assert.NotEmpty(t, res.body["publishedAt"])
	assert.Equal(t, []any{"cats"}, res.body["tags"])

	res = h.do(t, http.MethodGet, "/videos?channelId="+res.body["channelId"].(string), "", nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, list(t, res.body["items"]), 1)
	assert.NotContains(t, res.body, "nextCursor")

	_ = owner
}

// blobPut stores a small file at key with the type its extension implies,
// as the URL a creator is issued for it would require.
func blobPut(h *harness, key string) (blob.Object, error) {
	contentType := "image/jpeg"
	if strings.HasSuffix(key, ".vtt") {
		contentType = "text/vtt"
	}

	return h.Store.Put(context.Background(), key, strings.NewReader("img"),
		blob.PutOptions{ContentType: contentType})
}

func TestCreateVideoErrors(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	body := map[string]any{"title": "t", "filename": "f", "sizeBytes": 1}

	assert.Equal(t, http.StatusUnauthorized, h.do(t, http.MethodPost, "/videos", "", body).status)
	assert.Equal(
		t,
		http.StatusUnauthorized,
		h.do(t, http.MethodPost, "/videos", "bogus", body).status,
	)
	assert.Equal(
		t,
		http.StatusForbidden,
		h.do(t, http.MethodPost, "/videos", h.viewer(), body).status,
		"a caller without a channel",
	)

	res := h.do(t, http.MethodPost, "/videos", token, map[string]any{"title": "t", "filename": "f"})
	assert.Equal(t, http.StatusUnprocessableEntity, res.status, "sizeBytes is required")

	res = h.do(t, http.MethodPost, "/videos", token, map[string]any{
		"title": "t", "filename": "f", "sizeBytes": 1, "categoryId": uuid.NewV7().String(),
	})
	assert.Equal(t, http.StatusUnprocessableEntity, res.status, "an unknown category")
	assert.Contains(t, string(res.raw), "categoryId")

	h.Users.Err = status.Error(codes.Unavailable, "down")
	assert.Equal(
		t,
		http.StatusServiceUnavailable,
		h.do(t, http.MethodPost, "/videos", token, body).status,
	)
}

func TestOwnerOnlyEndpoints(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	video, upload := h.createVideo(t, token, 4)
	id, upID := video["id"].(string), upload["id"].(string)
	stranger := h.viewer()
	missing := uuid.NewV7().String()

	cases := []struct {
		method, path string
		body         any
	}{
		{http.MethodPatch, "/videos/%s", map[string]any{"title": "x"}},
		{http.MethodDelete, "/videos/%s", nil},
		{http.MethodPost, "/videos/%s/publish", map[string]any{}},
		{http.MethodPut, "/videos/%s/visibility", map[string]any{"visibility": "public"}},
		{http.MethodGet, "/videos/%s/transcode", nil},
		{http.MethodPut, "/videos/%s/thumbnail", map[string]any{"objectKey": "k"}},
		{http.MethodDelete, "/videos/%s/thumbnail", nil},
		{
			http.MethodPost,
			"/videos/%s/captions",
			map[string]any{"language": "en", "objectKey": "k"},
		},
		{http.MethodPut, "/videos/%s/captions/en", map[string]any{"objectKey": "k"}},
		{http.MethodDelete, "/videos/%s/captions/en", nil},
	}
	for _, c := range cases {
		path := strings.Replace(c.path, "%s", id, 1)
		assert.Equal(t, http.StatusUnauthorized, h.do(t, c.method, path, "", c.body).status, path)
		assert.Equal(
			t,
			http.StatusForbidden,
			h.do(t, c.method, path, stranger, c.body).status,
			path,
		)
		missingPath := strings.Replace(c.path, "%s", missing, 1)
		assert.Equal(
			t,
			http.StatusNotFound,
			h.do(t, c.method, missingPath, token, c.body).status,
			missingPath,
		)
	}

	uploads := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/uploads/%s", nil},
		{http.MethodDelete, "/uploads/%s", nil},
		{http.MethodPost, "/uploads/%s/parts", map[string]any{"partNumbers": []int{1}}},
		{
			http.MethodPost,
			"/uploads/%s/complete",
			map[string]any{"parts": []map[string]any{{"partNumber": 1, "etag": "x"}}},
		},
	}
	for _, c := range uploads {
		path := strings.Replace(c.path, "%s", upID, 1)
		assert.Equal(t, http.StatusUnauthorized, h.do(t, c.method, path, "", c.body).status, path)
		assert.Equal(
			t,
			http.StatusForbidden,
			h.do(t, c.method, path, stranger, c.body).status,
			path,
		)
		missingPath := strings.Replace(c.path, "%s", missing, 1)
		assert.Equal(
			t,
			http.StatusNotFound,
			h.do(t, c.method, missingPath, token, c.body).status,
			missingPath,
		)
	}

	res := h.do(
		t,
		http.MethodPost,
		"/uploads",
		stranger,
		map[string]any{"videoId": id, "sizeBytes": 4},
	)
	assert.Equal(t, http.StatusForbidden, res.status)
	res = h.do(
		t,
		http.MethodPost,
		"/uploads",
		token,
		map[string]any{"videoId": missing, "sizeBytes": 4},
	)
	assert.Equal(t, http.StatusNotFound, res.status)
	res = h.do(t, http.MethodPost, "/uploads", "", map[string]any{"videoId": id, "sizeBytes": 4})
	assert.Equal(t, http.StatusUnauthorized, res.status)
}

func TestUploadSessionsOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	video, upload := h.createVideo(t, token, 8)
	id, upID := video["id"].(string), upload["id"].(string)

	res := h.do(
		t,
		http.MethodPost,
		"/uploads/"+upID+"/parts",
		token,
		map[string]any{"partNumbers": []int{2}},
	)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	parts := list(t, res.body["parts"])
	require.Len(t, parts, 1)
	assert.Equal(t, float64(2), obj(t, parts[0])["partNumber"])
	assert.NotEmpty(t, obj(t, parts[0])["expiresAt"])

	res = h.do(
		t,
		http.MethodPost,
		"/uploads/"+upID+"/parts",
		token,
		map[string]any{"partNumbers": []int{9}},
	)
	assert.Equal(t, http.StatusUnprocessableEntity, res.status)

	res = h.do(
		t,
		http.MethodPost,
		"/uploads/"+upID+"/complete",
		token,
		map[string]any{
			"parts": []map[string]any{
				{"partNumber": 1, "etag": "x"},
				{"partNumber": 2, "etag": "y"},
			},
		},
	)
	assert.Equal(t, http.StatusUnprocessableEntity, res.status, "the parts never landed")

	res = h.do(t, http.MethodPost, "/uploads", token, map[string]any{"videoId": id, "sizeBytes": 4})
	assert.Equal(t, http.StatusConflict, res.status, "the video already has a session")

	assert.Equal(
		t,
		http.StatusNoContent,
		h.do(t, http.MethodDelete, "/uploads/"+upID, token, nil).status,
	)
	res = h.do(t, http.MethodGet, "/videos/"+id, token, nil)
	assert.Equal(t, "draft", res.body["status"])
	res = h.do(t, http.MethodGet, "/uploads/"+upID, token, nil)
	assert.Equal(t, "aborted", res.body["status"])
	res = h.do(
		t,
		http.MethodPost,
		"/uploads/"+upID+"/parts",
		token,
		map[string]any{"partNumbers": []int{1}},
	)
	assert.Equal(t, http.StatusConflict, res.status)

	res = h.do(t, http.MethodPost, "/uploads", token, map[string]any{
		"videoId": id, "sizeBytes": 6, "contentType": "video/mp4", "partCount": 1,
	})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))
	assert.Len(t, list(t, res.body["parts"]), 1)
	assert.Equal(t, float64(6), res.body["sizeBytes"])

	newUp := res.body
	data := []byte("abcdef")
	more := h.do(t, http.MethodPost, "/uploads/"+newUp["id"].(string)+"/parts", token,
		map[string]any{"partNumbers": []int{1, 2}})
	newUp["parts"] = more.body["parts"]
	manifest := putParts(t, newUp, data)
	res = h.do(t, http.MethodPost, "/uploads/"+newUp["id"].(string)+"/complete", token,
		map[string]any{"parts": manifest})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))

	res = h.do(t, http.MethodDelete, "/uploads/"+newUp["id"].(string), token, nil)
	assert.Equal(t, http.StatusConflict, res.status, "a completed session cannot be abandoned")
	res = h.do(t, http.MethodPost, "/uploads/"+newUp["id"].(string)+"/complete", token,
		map[string]any{"parts": manifest})
	assert.Equal(t, http.StatusConflict, res.status, "nor completed twice")
}

func TestListVideosOverHTTP(t *testing.T) {
	h := newHarness(t)
	for range 3 {
		h.Published(t)
	}

	res := h.do(t, http.MethodGet, "/videos?limit=2", "", nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, list(t, res.body["items"]), 2)
	cursor, ok := res.body["nextCursor"].(string)
	require.True(t, ok)

	res = h.do(t, http.MethodGet, "/videos?limit=2&cursor="+cursor, "", nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, list(t, res.body["items"]), 1)
	assert.NotContains(t, res.body, "nextCursor")

	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/videos?cursor=nope", "", nil).status,
	)
	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/videos?limit=0", "", nil).status,
	)

	res = h.do(t, http.MethodGet, "/videos?status=draft&categoryId="+uuid.NewV7().String(), "", nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Empty(t, list(t, res.body["items"]))
}

func TestAgeRestrictionOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, owner := h.creator()

	res := h.do(t, http.MethodPost, "/videos", token, map[string]any{
		"title": "Flagged", "filename": "f.mp4", "sizeBytes": 4, "ageRestricted": true,
	})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))
	assert.Equal(t, true, obj(t, res.body["video"])["ageRestricted"])
	video, _ := h.createVideo(t, token, 4)
	assert.Equal(t, false, video["ageRestricted"], "not age-restricted unless asked")

	_, v := h.Published(t)
	_, err := h.DB.Exec(`update video.videos set owner_id = $2 where id = $1`,
		v.ID.String(), owner.String())
	require.NoError(t, err)
	id := v.ID.String()

	res = h.do(t, http.MethodPatch, "/videos/"+id, token, map[string]any{"ageRestricted": true})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, true, res.body["ageRestricted"])

	restricted := h.viewer()
	h.Users.Restrict(h.tokens[restricted])
	h.Users.Restrict(owner)

	for _, path := range []string{
		"/videos/" + id, "/videos/" + id + "/thumbnails",
		"/videos/" + id + "/captions",
	} {
		res = h.do(t, http.MethodGet, path, restricted, nil)
		assert.Equal(t, http.StatusForbidden, res.status, path)
		assert.Equal(t, "age_restricted", res.body["type"], path)
		assert.Equal(t, "video "+id+" is age-restricted, and restricted mode applies to "+
			"this viewer: it is on, or whether it is on could not be checked",
			res.body["detail"], path)
	}

	res = h.do(t, http.MethodGet, "/videos/"+id, h.viewer(), nil)
	assert.Equal(t, http.StatusOK, res.status, "a viewer without restricted mode watches it")
	res = h.do(t, http.MethodGet, "/videos/"+id, "", nil)
	require.Equal(t, http.StatusOK, res.status, "so does an anonymous one")
	assert.Equal(t, true, res.body["ageRestricted"])
	assert.Equal(t, http.StatusOK, h.do(t, http.MethodGet, "/videos/"+id, token, nil).status,
		"and its owner, restricted mode or not")

	res = h.do(t, http.MethodGet, "/videos?channelId="+v.ChannelID.String(), restricted, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Empty(t, list(t, res.body["items"]), "left out of the channel's list")
	res = h.do(t, http.MethodGet, "/videos?channelId="+v.ChannelID.String(), "", nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, list(t, res.body["items"]), 1)

	res = h.do(t, http.MethodPut, "/videos/"+id+"/visibility", token,
		map[string]any{"visibility": "private"})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(t, http.MethodGet, "/videos/"+id, restricted, nil).status,
		"a video the viewer could not see anyway is still absent, not refused",
	)
}

func TestManageAVideoOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, owner := h.creator()
	_, v := h.Ready(t)
	_, err := h.DB.Exec(
		`update video.videos set owner_id = $2 where id = $1`,
		v.ID.String(),
		owner.String(),
	)
	require.NoError(t, err)
	id := v.ID.String()

	res := h.do(t, http.MethodPatch, "/videos/"+id, token, map[string]any{
		"title": "Renamed", "description": "about", "tags": []string{"x"},
	})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "Renamed", res.body["title"])
	assert.Equal(t, "about", res.body["description"])
	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(t, http.MethodPatch, "/videos/"+id, token, map[string]any{}).status,
		"an update must change something",
	)
	assert.Equal(t, http.StatusUnprocessableEntity, h.do(t, http.MethodPatch, "/videos/"+id, token,
		map[string]any{"categoryId": uuid.NewV7().String()}).status)

	scheduled := h.Clock.Now().Add(time.Hour).Format(time.RFC3339)
	res = h.do(t, http.MethodPost, "/videos/"+id+"/publish", token,
		map[string]any{"scheduledAt": scheduled, "visibility": "unlisted"})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "ready", res.body["status"])
	assert.Equal(t, scheduled, res.body["scheduledAt"])
	assert.Equal(t, "unlisted", res.body["visibility"])

	res = h.do(t, http.MethodPost, "/videos/"+id+"/publish", token, map[string]any{})
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "published", res.body["status"])
	assert.Equal(
		t,
		http.StatusOK,
		h.do(t, http.MethodGet, "/videos/"+id, "", nil).status,
		"unlisted is watchable",
	)

	res = h.do(
		t,
		http.MethodPost,
		"/videos/"+id+"/publish",
		token,
		map[string]any{"scheduledAt": scheduled},
	)
	assert.Equal(t, http.StatusConflict, res.status)

	res = h.do(
		t,
		http.MethodPut,
		"/videos/"+id+"/visibility",
		token,
		map[string]any{"visibility": "private"},
	)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "private", res.body["visibility"])
	assert.Equal(t, http.StatusNotFound, h.do(t, http.MethodGet, "/videos/"+id, "", nil).status,
		"a private video is reported absent, not forbidden")
	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(t, http.MethodGet, "/videos/"+id+"/captions", "", nil).status,
	)
	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(t, http.MethodGet, "/videos/"+id+"/thumbnails", h.viewer(), nil).status,
	)
	assert.Len(t, h.Events(t, videocontract.SubjectVisibilityChanged), 1)

	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(
			t,
			http.MethodPut,
			"/videos/"+id+"/visibility",
			token,
			map[string]any{"visibility": "secret"},
		).status,
	)

	assert.Equal(
		t,
		http.StatusAccepted,
		h.do(t, http.MethodDelete, "/videos/"+id, token, nil).status,
	)
	assert.Equal(t, http.StatusNotFound, h.do(t, http.MethodGet, "/videos/"+id, token, nil).status)
	assert.Len(t, h.Events(t, videocontract.SubjectDeleted), 1)
}

func TestPublishConflictOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	video, _ := h.createVideo(t, token, 4)
	id := video["id"].(string)

	_, err := h.DB.Exec(`update video.videos set status = 'failed' where id = $1`, id)
	require.NoError(t, err)
	res := h.do(t, http.MethodPost, "/videos/"+id+"/publish", token, map[string]any{})
	assert.Equal(t, http.StatusConflict, res.status)

	res = h.do(t, http.MethodPost, "/videos/"+id+"/publish", token, nil)
	assert.Equal(t, http.StatusConflict, res.status, "with no body too")
}

// The publish body is optional: none, a literal null and {} all publish
// now; a future scheduledAt schedules.
func TestPublishBodies(t *testing.T) {
	h := newHarness(t)
	token, owner := h.creator()
	ready := func() string {
		_, v := h.Ready(t)
		_, err := h.DB.Exec(
			`update video.videos set owner_id = $2 where id = $1`,
			v.ID.String(),
			owner.String(),
		)
		require.NoError(t, err)
		return v.ID.String()
	}

	for name, body := range map[string]any{"no body": nil, "null": "null", "empty object": map[string]any{}} {
		id := ready()
		res := h.do(t, http.MethodPost, "/videos/"+id+"/publish", token, body)
		require.Equal(t, http.StatusOK, res.status, "%s: %s", name, res.raw)
		assert.Equal(t, "published", res.body["status"], name)
		assert.Equal(t, "public", res.body["visibility"], name)
		assert.NotEmpty(t, res.body["publishedAt"], name)
	}
	assert.Len(t, h.Events(t, videocontract.SubjectPublished), 3)

	id := ready()
	at := h.Clock.Now().Add(time.Hour).Format(time.RFC3339)
	res := h.do(
		t,
		http.MethodPost,
		"/videos/"+id+"/publish",
		token,
		map[string]any{"scheduledAt": at},
	)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "ready", res.body["status"], "scheduled, not yet visible")
	assert.Equal(t, at, res.body["scheduledAt"])
	assert.Len(t, h.Events(t, videocontract.SubjectPublished), 3)

	res = h.do(t, http.MethodPost, "/videos/"+id+"/publish", token, `{"scheduledAt": "tomorrow"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, res.status, "a present body is still validated")
}

func TestTranscodeStatusOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	video, _ := h.createVideo(t, token, 4)
	id := video["id"].(string)
	path := "/videos/" + id + "/transcode"

	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(t, http.MethodGet, path, token, nil).status,
		"no job yet",
	)

	h.Transcode.SetJob(uuid.MustParse(id), &transcodecontract.JobStatus{
		JobId: "not-a-uuid", State: transcodecontract.JobState_JOB_STATE_FAILED,
		FailureReason: "bad codec", CompletedAt: timestamppb.New(h.Clock.Now()),
	})
	res := h.do(t, http.MethodGet, path, token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "failed", res.body["state"])
	assert.Equal(t, "bad codec", res.body["failureReason"])
	assert.NotContains(t, res.body, "jobId", "a job id that is not a UUID is omitted")
	assert.NotEmpty(t, res.body["completedAt"])

	h.Transcode.SetJob(uuid.MustParse(id), &transcodecontract.JobStatus{})
	res = h.do(t, http.MethodGet, path, token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "queued", res.body["state"], "an unspecified state reads as queued")

	h.Transcode.Err = errors.New("connection refused")
	assert.Equal(t, http.StatusServiceUnavailable, h.do(t, http.MethodGet, path, token, nil).status)
}

func TestCaptionsOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	video, _ := h.createVideo(t, token, 4)
	id := video["id"].(string)
	key := blob.Keys.Caption(id, "en")
	_, err := blobPut(h, key)
	require.NoError(t, err)

	res := h.do(t, http.MethodPost, "/videos/"+id+"/captions", token,
		map[string]any{"language": "en", "label": "English", "objectKey": key})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))
	assert.Equal(t, "en", res.body["language"])
	assert.Equal(t, "English", res.body["label"])
	assert.Equal(t, false, res.body["automatic"])
	assert.Contains(t, res.body["url"], "signature=")

	res = h.do(
		t,
		http.MethodPost,
		"/videos/"+id+"/captions",
		token,
		map[string]any{"language": "en", "objectKey": key},
	)
	assert.Equal(t, http.StatusConflict, res.status)
	res = h.do(t, http.MethodPost, "/videos/"+id+"/captions", token,
		map[string]any{"language": "de", "objectKey": key})
	assert.Equal(t, http.StatusUnprocessableEntity, res.status, "the key must be the track's own")

	res = h.do(
		t,
		http.MethodPut,
		"/videos/"+id+"/captions/en",
		token,
		map[string]any{"objectKey": key},
	)
	require.Equal(t, http.StatusOK, res.status)
	assert.NotContains(t, res.body, "label", "the replacement had none")
	res = h.do(t, http.MethodPut, "/videos/"+id+"/captions/de", token,
		map[string]any{"objectKey": blob.Keys.Caption(id, "de")})
	assert.Equal(t, http.StatusUnprocessableEntity, res.status)

	res = h.do(t, http.MethodGet, "/videos/"+id+"/captions", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, list(t, res.body["items"]), 1)

	assert.Equal(
		t,
		http.StatusNoContent,
		h.do(t, http.MethodDelete, "/videos/"+id+"/captions/en", token, nil).status,
	)
	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(t, http.MethodDelete, "/videos/"+id+"/captions/en", token, nil).status,
	)
}

func TestThumbnailsOverHTTP(t *testing.T) {
	h := newHarness(t)
	token, _ := h.creator()
	video, _ := h.createVideo(t, token, 4)
	id := video["id"].(string)

	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(t, http.MethodDelete, "/videos/"+id+"/thumbnail", token, nil).status,
		"nothing generated to revert to",
	)

	_, err := blobPut(h, blob.Keys.Thumbnail(id, "0"))
	require.NoError(t, err)
	custom := blob.Keys.Thumbnail(id, "custom-1")
	_, err = blobPut(h, custom)
	require.NoError(t, err)

	res := h.do(
		t,
		http.MethodPut,
		"/videos/"+id+"/thumbnail",
		token,
		map[string]any{"objectKey": custom},
	)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "uploaded", res.body["kind"])
	assert.Equal(t, true, res.body["selected"])
	assert.Equal(t, h.Store.PublicURL(custom), res.body["url"])
	assert.NotEmpty(t, res.body["id"])

	res = h.do(
		t,
		http.MethodPut,
		"/videos/"+id+"/thumbnail",
		token,
		map[string]any{"objectKey": "images/x.jpg"},
	)
	assert.Equal(t, http.StatusUnprocessableEntity, res.status)

	res = h.do(t, http.MethodGet, "/videos/"+id+"/thumbnails", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, list(t, res.body["items"]), 2)

	res = h.do(t, http.MethodDelete, "/videos/"+id+"/thumbnail", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "generated", res.body["kind"])
}

func TestListCategoriesOverHTTP(t *testing.T) {
	h := newHarness(t)

	res := h.do(t, http.MethodGet, "/categories", "", nil)
	require.Equal(t, http.StatusOK, res.status)
	items := list(t, res.body["items"])
	require.Len(t, items, 15)
	first := obj(t, items[0])
	assert.Equal(t, "Film & Animation", first["name"])
	assert.Equal(t, "film-animation", first["slug"])
	assert.Equal(t, "01928000-0000-7000-8000-000000000001", first["id"])
}

// A database failure is a 500 whose detail is withheld.
func TestInternalErrorsAreWithheld(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.DB.Close())

	for _, path := range []string{"/categories", "/videos", "/videos/" + uuid.NewV7().String()} {
		res := h.do(t, http.MethodGet, path, "", nil)
		assert.Equal(t, http.StatusInternalServerError, res.status, path)
		assert.NotContains(t, string(res.raw), "sql", path)
	}
}

// Handler methods reached without a caller, as an in-process caller might,
// answer 401 rather than panic.
func TestHandlerRequiresACaller(t *testing.T) {
	h := newHarness(t)
	s := api.NewService(h.Service, h.Store.PublicURL)
	ctx := context.Background()
	id := uuid.NewV7()

	_, err := s.CreateVideo(ctx, api.CreateVideoRequest{})
	assertStatus(t, http.StatusUnauthorized, err)
	_, err = s.CreateUpload(ctx, api.CreateUploadRequest{})
	assertStatus(t, http.StatusUnauthorized, err)
	_, err = s.UpdateVideo(ctx, api.UpdateVideoRequest{Path: api.UpdateVideoPathParams{ID: id}})
	assertStatus(t, http.StatusUnauthorized, err)
	_, err = s.GetUpload(ctx, api.GetUploadRequest{Path: api.GetUploadPathParams{ID: id}})
	assertStatus(t, http.StatusUnauthorized, err)

	// Captions and thumbnails of a missing video are 404s.
	_, err = s.ListCaptions(ctx, api.ListCaptionsRequest{Path: api.ListCaptionsPathParams{ID: id}})
	assertStatus(t, http.StatusNotFound, err)
	_, err = s.ListThumbnails(
		ctx,
		api.ListThumbnailsRequest{Path: api.ListThumbnailsPathParams{ID: id}},
	)
	assertStatus(t, http.StatusNotFound, err)
}

func assertStatus(t *testing.T, want int, err error) {
	t.Helper()
	var p *apierr.Problem
	require.ErrorAs(t, err, &p)
	assert.Equal(t, want, p.StatusCode())
}

// Every module-level failure the service can report maps to the response
// the specification documents.
func TestServiceFailuresMapToStatuses(t *testing.T) {
	cases := map[error]int{
		models.ErrNotFound:       http.StatusNotFound,
		models.ErrForbidden:      http.StatusForbidden,
		models.ErrNoChannel:      http.StatusForbidden,
		models.ErrUnavailable:    http.StatusServiceUnavailable,
		models.Conflict("taken"): http.StatusConflict,
		models.Transition(models.StatusDraft, models.StatusPublished): http.StatusConflict,
		models.Invalid("parts", "missing"):                            http.StatusUnprocessableEntity,
	}
	for in, want := range cases {
		assertStatus(t, want, api.Problem(in, "video", "x"))
	}

	other := errors.New("boom")
	assert.Equal(
		t,
		other,
		api.Problem(other, "video", "x"),
		"anything else passes through to a 500",
	)
}
