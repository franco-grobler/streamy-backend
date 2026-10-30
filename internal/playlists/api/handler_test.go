package api_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/playlists/api"
	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/internal/playlists/playliststest"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

type harness struct {
	*playliststest.Env
	server *httptest.Server
	tokens *playliststest.Tokens
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	e := playliststest.New(t)
	h := &harness{Env: e, tokens: playliststest.NewTokens()}
	h.server = httptest.NewServer(api.NewServer(api.NewService(e.Service), authn.New(h.tokens, "")))
	t.Cleanup(h.server.Close)

	return h
}

// user returns a new user and their token.
func (h *harness) user() (uuid.UUID, string) {
	id := uuid.NewV7()
	return id, h.tokens.Issue(id)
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

func (h *harness) createPlaylist(t *testing.T, token, visibility string) string {
	t.Helper()

	res := h.do(t, http.MethodPost, "/playlists", token, map[string]any{
		"title": "Road trip", "visibility": visibility,
	})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))

	return res.body["id"].(string)
}

func (h *harness) addItem(t *testing.T, token, playlist string, video uuid.UUID) map[string]any {
	t.Helper()

	res := h.do(t, http.MethodPost, "/playlists/"+playlist+"/items", token,
		map[string]any{"videoId": video.String()})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))

	return res.body
}

func TestCreateAndGetPlaylist(t *testing.T) {
	h := newHarness(t)
	owner, token := h.user()
	channel := h.Users.Give(owner)

	res := h.do(t, http.MethodPost, "/playlists", token, map[string]any{
		"title": "Road trip", "description": "for the drive", "visibility": "public",
	})
	require.Equal(t, http.StatusCreated, res.status, string(res.raw))
	assert.Equal(t, "Road trip", res.body["title"])
	assert.Equal(t, "for the drive", res.body["description"])
	assert.Equal(t, "user", res.body["kind"])
	assert.Equal(t, "public", res.body["visibility"])
	assert.Equal(t, owner.String(), res.body["ownerId"])
	assert.Equal(t, channel.String(), res.body["channelId"])
	assert.EqualValues(t, 0, res.body["itemCount"])
	id := res.body["id"].(string)

	video := h.Video.Publish(owner)
	item := h.addItem(t, token, id, video)
	assert.Equal(t, video.String(), item["videoId"])
	assert.Equal(t, "1", item["position"])
	assert.Equal(t, false, item["unavailable"])
	assert.NotEmpty(t, item["addedAt"])

	got := h.do(t, http.MethodGet, "/playlists/"+id, "", nil)
	require.Equal(t, http.StatusOK, got.status, string(got.raw))
	pl := obj(t, got.body["playlist"])
	assert.EqualValues(t, 1, pl["itemCount"])
	assert.Equal(t, "https://img.test/"+video.String()+".jpg", pl["thumbnailUrl"])
	items := list(t, obj(t, got.body["items"])["items"])
	require.Len(t, items, 1)
	assert.Equal(t, video.String(), obj(t, items[0])["videoId"])

	private := h.createPlaylist(t, token, "private")
	pres := h.do(t, http.MethodGet, "/playlists/"+private, "", nil)
	require.Equal(
		t,
		http.StatusOK,
		h.do(t, http.MethodGet, "/playlists/"+private, token, nil).status,
	)
	assert.Equal(t, http.StatusNotFound, pres.status, "private is absent to others")
	assert.NotContains(
		t,
		obj(t, h.do(t, http.MethodGet, "/playlists/"+private, token, nil).body["playlist"]),
		"channelId",
		"only a public playlist is attributed",
	)
}

func TestCreateValidation(t *testing.T) {
	h := newHarness(t)
	_, token := h.user()

	assert.Equal(t, http.StatusUnauthorized,
		h.do(t, http.MethodPost, "/playlists", "", map[string]any{"title": "x"}).status)
	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodPost, "/playlists", token, map[string]any{"title": ""}).status)
	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodPost, "/playlists", token, map[string]any{
			"title": "x", "visibility": "secret",
		}).status)
	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(t, http.MethodPost, "/playlists", token, "{").status,
	)

	res := h.do(t, http.MethodPost, "/playlists", token, map[string]any{"title": "x"})
	require.Equal(t, http.StatusCreated, res.status)
	assert.Equal(t, "private", res.body["visibility"], "private by default")
}

func TestListPlaylists(t *testing.T) {
	h := newHarness(t)
	owner, token := h.user()
	channel := h.Users.Give(owner)
	public := h.createPlaylist(t, token, "public")
	h.createPlaylist(t, token, "private")
	third := h.createPlaylist(t, token, "public")

	assert.Equal(t, http.StatusUnauthorized, h.do(t, http.MethodGet, "/playlists", "", nil).status,
		"no channel and no caller")

	own := h.do(t, http.MethodGet, "/playlists?limit=2", token, nil)
	require.Equal(t, http.StatusOK, own.status, string(own.raw))
	page := list(t, own.body["items"])
	require.Len(t, page, 2)
	assert.Equal(t, third, obj(t, page[0])["id"])
	cursor, ok := own.body["nextCursor"].(string)
	require.True(t, ok)

	rest := h.do(t, http.MethodGet, "/playlists?limit=2&cursor="+cursor, token, nil)
	require.Equal(t, http.StatusOK, rest.status)
	require.Len(t, list(t, rest.body["items"]), 1)
	assert.Equal(t, public, obj(t, list(t, rest.body["items"])[0])["id"])
	assert.NotContains(t, rest.body, "nextCursor")

	ch := h.do(t, http.MethodGet, "/playlists?channelId="+channel.String(), "", nil)
	require.Equal(t, http.StatusOK, ch.status, string(ch.raw))
	assert.Len(t, list(t, ch.body["items"]), 2, "a channel's public playlists, anonymously")

	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/playlists?cursor=nope", token, nil).status)
	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/playlists?limit=101", token, nil).status)
	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/playlists?channelId=junk", "", nil).status)
}

func TestUpdateAndDeletePlaylist(t *testing.T) {
	h := newHarness(t)
	_, token := h.user()
	_, other := h.user()
	id := h.createPlaylist(t, token, "private")

	res := h.do(t, http.MethodPatch, "/playlists/"+id, token, map[string]any{
		"title": "Renamed", "visibility": "unlisted",
	})
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, "Renamed", res.body["title"])
	assert.Equal(t, "unlisted", res.body["visibility"])

	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodPatch, "/playlists/"+id, token, map[string]any{}).status,
		"an empty patch")
	assert.Equal(t, http.StatusForbidden,
		h.do(t, http.MethodPatch, "/playlists/"+id, other, map[string]any{"title": "x"}).status)
	assert.Equal(t, http.StatusNotFound,
		h.do(t, http.MethodPatch, "/playlists/"+uuid.NewV7().String(), token,
			map[string]any{"title": "x"}).status)
	assert.Equal(t, http.StatusUnauthorized,
		h.do(t, http.MethodPatch, "/playlists/"+id, "", map[string]any{"title": "x"}).status)

	later := h.do(t, http.MethodGet, "/users/me/watch-later", token, nil)
	laterID := obj(t, later.body["playlist"])["id"].(string)
	assert.Equal(
		t,
		http.StatusConflict,
		h.do(
			t,
			http.MethodPatch,
			"/playlists/"+laterID,
			token,
			map[string]any{"title": "x"},
		).status,
	)
	assert.Equal(t, http.StatusConflict,
		h.do(t, http.MethodDelete, "/playlists/"+laterID, token, nil).status)

	assert.Equal(
		t,
		http.StatusForbidden,
		h.do(t, http.MethodDelete, "/playlists/"+id, other, nil).status,
	)
	assert.Equal(
		t,
		http.StatusNoContent,
		h.do(t, http.MethodDelete, "/playlists/"+id, token, nil).status,
	)
	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(t, http.MethodDelete, "/playlists/"+id, token, nil).status,
	)
	assert.Equal(
		t,
		http.StatusUnauthorized,
		h.do(t, http.MethodDelete, "/playlists/"+id, "", nil).status,
	)
}

func TestItems(t *testing.T) {
	h := newHarness(t)
	owner, token := h.user()
	_, other := h.user()
	id := h.createPlaylist(t, token, "public")
	var items []map[string]any
	for range 3 {
		items = append(items, h.addItem(t, token, id, h.Video.Publish(owner)))
	}

	page := h.do(t, http.MethodGet, "/playlists/"+id+"/items?limit=2", "", nil)
	require.Equal(t, http.StatusOK, page.status, string(page.raw))
	require.Len(t, list(t, page.body["items"]), 2)
	cursor := page.body["nextCursor"].(string)
	next := h.do(t, http.MethodGet, "/playlists/"+id+"/items?cursor="+cursor, "", nil)
	require.Equal(t, http.StatusOK, next.status)
	require.Len(t, list(t, next.body["items"]), 1)
	assert.Equal(t, items[2]["id"], obj(t, list(t, next.body["items"])[0])["id"])

	for _, bad := range []string{
		"nope!",
		base64.RawURLEncoding.EncodeToString([]byte("1")),
		base64.RawURLEncoding.EncodeToString([]byte("x/" + uuid.NewV7().String())),
		base64.RawURLEncoding.EncodeToString([]byte("1/junk")),
	} {
		assert.Equal(t, http.StatusUnprocessableEntity,
			h.do(t, http.MethodGet, "/playlists/"+id+"/items?cursor="+bad, "", nil).status, bad)
	}

	moved := h.do(t, http.MethodPatch, "/playlists/"+id+"/items/"+items[2]["id"].(string), token,
		map[string]any{"afterItemId": items[0]["id"]})
	require.Equal(t, http.StatusOK, moved.status, string(moved.raw))
	assert.Equal(t, "1.5", moved.body["position"])

	front := h.do(t, http.MethodPatch, "/playlists/"+id+"/items/"+items[1]["id"].(string), token,
		map[string]any{})
	require.Equal(t, http.StatusOK, front.status, string(front.raw))
	assert.Equal(t, "0", front.body["position"])

	all := list(t, h.do(t, http.MethodGet, "/playlists/"+id+"/items", "", nil).body["items"])
	got := make([]any, len(all))
	for i, it := range all {
		got[i] = obj(t, it)["id"]
	}
	assert.Equal(t, []any{items[1]["id"], items[0]["id"], items[2]["id"]}, got)

	itemPath := "/playlists/" + id + "/items/" + items[0]["id"].(string)
	assert.Equal(
		t,
		http.StatusForbidden,
		h.do(t, http.MethodPatch, itemPath, other, map[string]any{}).status,
	)
	assert.Equal(t, http.StatusNotFound, h.do(t, http.MethodPatch,
		"/playlists/"+id+"/items/"+uuid.NewV7().String(), token, map[string]any{}).status)
	assert.Equal(t, http.StatusForbidden, h.do(t, http.MethodDelete, itemPath, other, nil).status)
	assert.Equal(t, http.StatusNoContent, h.do(t, http.MethodDelete, itemPath, token, nil).status)
	assert.Equal(t, http.StatusNotFound, h.do(t, http.MethodDelete, itemPath, token, nil).status)

	addPath := "/playlists/" + id + "/items"
	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(
			t,
			http.MethodPost,
			addPath,
			token,
			map[string]any{"videoId": uuid.NewV7().String()},
		).status,
		"no such video",
	)
	assert.Equal(
		t,
		http.StatusConflict,
		h.do(
			t,
			http.MethodPost,
			addPath,
			token,
			map[string]any{"videoId": items[1]["videoId"]},
		).status,
		"already there",
	)
	assert.Equal(
		t,
		http.StatusForbidden,
		h.do(
			t,
			http.MethodPost,
			addPath,
			other,
			map[string]any{"videoId": uuid.NewV7().String()},
		).status,
	)
	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(t, http.MethodPost, addPath, token, map[string]any{}).status,
	)

	h.Video.VisibleErr = playliststest.ErrDown
	assert.Equal(
		t,
		http.StatusServiceUnavailable,
		h.do(
			t,
			http.MethodPost,
			addPath,
			token,
			map[string]any{"videoId": h.Video.Publish(owner).String()},
		).status,
	)
}

// A video made private is left out of what another viewer sees, while its
// owner sees it marked unavailable in its place.
func TestHiddenItemsOverHTTP(t *testing.T) {
	h := newHarness(t)
	owner, token := h.user()
	_, other := h.user()
	id := h.createPlaylist(t, token, "public")
	hidden := h.Video.Publish(uuid.NewV7())
	h.addItem(t, token, id, hidden)
	h.addItem(t, token, id, h.Video.Publish(owner))
	h.Video.SetVisibility(hidden, videocontract.Visibility_VISIBILITY_PRIVATE)

	for _, tok := range []string{"", other} {
		res := h.do(t, http.MethodGet, "/playlists/"+id+"/items", tok, nil)
		require.Equal(t, http.StatusOK, res.status)
		items := list(t, res.body["items"])
		require.Len(t, items, 1)
		assert.NotEqual(t, hidden.String(), obj(t, items[0])["videoId"])
	}

	res := h.do(t, http.MethodGet, "/playlists/"+id+"/items", token, nil)
	items := list(t, res.body["items"])
	require.Len(t, items, 2)
	assert.Equal(t, true, obj(t, items[0])["unavailable"])

	assert.Equal(t, http.StatusNotFound,
		h.do(t, http.MethodGet, "/playlists/"+uuid.NewV7().String()+"/items", "", nil).status)
}

func TestWatchLaterAndLiked(t *testing.T) {
	h := newHarness(t)
	owner, token := h.user()
	video := h.Video.Publish(uuid.NewV7())

	for _, path := range []string{"/users/me/watch-later", "/users/me/liked"} {
		assert.Equal(
			t,
			http.StatusUnauthorized,
			h.do(t, http.MethodGet, path, "", nil).status,
			path,
		)
	}

	first := h.do(t, http.MethodPut, "/users/me/watch-later/"+video.String(), token, nil)
	require.Equal(t, http.StatusOK, first.status, string(first.raw))
	again := h.do(t, http.MethodPut, "/users/me/watch-later/"+video.String(), token, nil)
	require.Equal(t, http.StatusOK, again.status)
	assert.Equal(t, first.body["id"], again.body["id"], "idempotent")

	assert.Equal(t, http.StatusNotFound,
		h.do(t, http.MethodPut, "/users/me/watch-later/"+uuid.NewV7().String(), token, nil).status)

	later := h.do(t, http.MethodGet, "/users/me/watch-later?limit=10", token, nil)
	require.Equal(t, http.StatusOK, later.status, string(later.raw))
	pl := obj(t, later.body["playlist"])
	assert.Equal(t, "watch-later", pl["kind"])
	assert.Equal(t, "private", pl["visibility"])
	assert.Len(t, list(t, obj(t, later.body["items"])["items"]), 1)

	// Reachable as an ordinary playlist too.
	byID := h.do(t, http.MethodGet, "/playlists/"+pl["id"].(string), token, nil)
	assert.Equal(t, http.StatusOK, byID.status)

	assert.Equal(t, http.StatusNoContent,
		h.do(t, http.MethodDelete, "/users/me/watch-later/"+video.String(), token, nil).status)
	assert.Equal(t, http.StatusNoContent,
		h.do(t, http.MethodDelete, "/users/me/watch-later/"+video.String(), token, nil).status,
		"removing what is not there succeeds")

	playliststest.Apply(t, h.Env, engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{
			ViewerId: owner.String(), VideoId: video.String(),
			Current: engagementcontract.Rating_RATING_LIKE,
		}, h.Service.OnRatingChanged)

	liked := h.do(t, http.MethodGet, "/users/me/liked", token, nil)
	require.Equal(t, http.StatusOK, liked.status, string(liked.raw))
	assert.Equal(t, "liked", obj(t, liked.body["playlist"])["kind"])
	items := list(t, obj(t, liked.body["items"])["items"])
	require.Len(t, items, 1)
	assert.Equal(t, video.String(), obj(t, items[0])["videoId"])

	likedID := obj(t, liked.body["playlist"])["id"].(string)
	assert.Equal(
		t,
		http.StatusConflict,
		h.do(
			t,
			http.MethodPost,
			"/playlists/"+likedID+"/items",
			token,
			map[string]any{
				"videoId": video.String(),
			},
		).status,
		"Liked Videos cannot be written directly",
	)

	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/users/me/liked?cursor=nope", token, nil).status)
}

// Unrecognised errors pass through problem unchanged, and become a 500.
func TestProblemPassesUnknownErrors(t *testing.T) {
	boom := errors.New("boom")
	assert.Equal(t, boom, api.Problem(boom, "playlist", 1))

	var p *apierr.Problem
	require.ErrorAs(t, api.Problem(models.ErrUnavailable, "playlist", 1), &p)
	assert.Equal(t, http.StatusServiceUnavailable, p.StatusCode())
}

// The handler's own failures surface: a database that cannot answer is a
// 500, with its detail withheld.
func TestServerErrors(t *testing.T) {
	h := newHarness(t)
	_, token := h.user()
	id := h.createPlaylist(t, token, "public")
	require.NoError(t, h.DB.Close())

	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/playlists"},
		{http.MethodGet, "/playlists/" + id},
		{http.MethodGet, "/users/me/watch-later"},
	} {
		assert.Equal(
			t,
			http.StatusInternalServerError,
			h.do(t, c.method, c.path, token, nil).status,
			c.path,
		)
	}
	assert.Equal(t, http.StatusInternalServerError,
		h.do(t, http.MethodPost, "/playlists", token, map[string]any{"title": "x"}).status)
}

// The generated server refuses anonymous calls to the endpoints that need a
// user before they reach the handler; called directly, the handler refuses
// them itself.
func TestHandlerRequiresACaller(t *testing.T) {
	s := api.NewService(nil)
	ctx := t.Context()
	refused := func(err error) {
		t.Helper()
		var p *apierr.Problem
		require.ErrorAs(t, err, &p)
		assert.Equal(t, http.StatusUnauthorized, p.StatusCode())
	}

	_, err := s.CreatePlaylist(ctx, api.CreatePlaylistRequest{})
	refused(err)
	_, err = s.UpdatePlaylist(ctx, api.UpdatePlaylistRequest{})
	refused(err)
	_, err = s.DeletePlaylist(ctx, api.DeletePlaylistRequest{})
	refused(err)
	_, err = s.AddPlaylistItem(ctx, api.AddPlaylistItemRequest{})
	refused(err)
	_, err = s.MovePlaylistItem(ctx, api.MovePlaylistItemRequest{})
	refused(err)
	_, err = s.DeletePlaylistItem(ctx, api.DeletePlaylistItemRequest{})
	refused(err)
	_, err = s.GetWatchLater(ctx, api.GetWatchLaterRequest{})
	refused(err)
	_, err = s.GetLikedVideos(ctx, api.GetLikedVideosRequest{})
	refused(err)
	_, err = s.AddToWatchLater(ctx, api.AddToWatchLaterRequest{})
	refused(err)
	_, err = s.RemoveFromWatchLater(ctx, api.RemoveFromWatchLaterRequest{})
	refused(err)
}

// A store failure on a write is a 500 too.
func TestWriteServerErrors(t *testing.T) {
	h := newHarness(t)
	_, token := h.user()
	id := h.createPlaylist(t, token, "public")
	video := h.Video.Publish(uuid.NewV7())
	require.NoError(t, h.DB.Close())

	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/playlists/" + id + "/items", nil},
		{http.MethodPost, "/playlists/" + id + "/items", map[string]any{"videoId": video.String()}},
		{http.MethodPatch, "/playlists/" + id, map[string]any{"title": "x"}},
		{http.MethodDelete, "/playlists/" + id, nil},
		{http.MethodPatch, "/playlists/" + id + "/items/" + video.String(), map[string]any{}},
		{http.MethodDelete, "/playlists/" + id + "/items/" + video.String(), nil},
		{http.MethodPut, "/users/me/watch-later/" + video.String(), nil},
		{http.MethodDelete, "/users/me/watch-later/" + video.String(), nil},
		{http.MethodGet, "/users/me/liked", nil},
	} {
		assert.Equal(t, http.StatusInternalServerError,
			h.do(t, c.method, c.path, token, c.body).status, c.method+" "+c.path)
	}
}
