package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/search/api"
	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/internal/search/searchtest"
	"github.com/franco-grobler/streamy-backend/internal/search/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

type harness struct {
	*searchtest.Env
	server   *httptest.Server
	tokens   *searchtest.Tokens
	operator uuid.UUID
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	e := searchtest.New(t)
	h := &harness{Env: e, tokens: searchtest.NewTokens(), operator: uuid.NewV7()}
	isOperator := func(id uuid.UUID) bool { return id == h.operator }
	h.server = httptest.NewServer(api.NewServer(api.NewService(e.Service, isOperator),
		authn.New(h.tokens, "")))
	t.Cleanup(h.server.Close)

	return h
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

func TestSearch(t *testing.T) {
	h := newHarness(t)
	owner := uuid.NewV7()
	channel := h.CreateChannel(t, owner, "@astro", "Astronomy nightly")
	video := h.PublishVideo(t, channel, "Astronomy for beginners", "Look up")
	h.Engagement.Set(video.String(), 12, 3)
	h.PublishVideo(t, channel, "Astronomy advanced", "")
	playlist := h.CreatePlaylist(t, owner, channel, "Astronomy collection")

	res := h.do(t, http.MethodGet, "/search?q=astronomy&limit=10", "", nil)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	items := list(t, res.body["items"])
	require.Len(t, items, 4)
	assert.Equal(t, []any{}, res.body["degraded"], "present and empty when nothing failed")
	assert.NotContains(t, res.body, "nextCursor")

	byType := map[string]map[string]any{}
	for _, it := range items {
		m := obj(t, it)
		assert.NotNil(t, m["score"])
		switch m["type"] {
		case "video":
			v := obj(t, m["video"])
			if v["id"] == video.String() {
				byType["video"] = v
			}
		case "channel":
			byType["channel"] = obj(t, m["channel"])
		case "playlist":
			byType["playlist"] = obj(t, m["playlist"])
		}
	}

	v := byType["video"]
	assert.Equal(t, "Astronomy for beginners", v["title"])
	assert.Equal(t, "Look up", v["description"])
	assert.Equal(t, channel.String(), v["channelId"])
	assert.Equal(t, "Astronomy nightly", v["channelTitle"])
	assert.Equal(t, "https://img.test/"+video.String()+".jpg", v["thumbnailUrl"])
	assert.EqualValues(t, 60, v["durationSeconds"])
	assert.EqualValues(t, 12, v["views"])
	assert.EqualValues(t, 3, v["likes"])
	assert.NotEmpty(t, v["publishedAt"])

	c := byType["channel"]
	assert.Equal(t, channel.String(), c["id"])
	assert.Equal(t, "@astro", c["handle"])
	assert.Equal(t, "Astronomy nightly", c["title"])
	assert.NotEmpty(t, c["avatarUrl"])

	p := byType["playlist"]
	assert.Equal(t, playlist.String(), p["id"])
	assert.EqualValues(t, 3, p["itemCount"])
	assert.Equal(t, "Astronomy nightly", p["channelTitle"])

	only := h.do(t, http.MethodGet, "/search?q=astronomy&type=channel", "", nil)
	require.Equal(t, http.StatusOK, only.status)
	assert.Len(t, list(t, only.body["items"]), 1)

	filtered := h.do(
		t,
		http.MethodGet,
		"/search?q=astronomy&minDurationSeconds=1&maxDurationSeconds=100"+
			"&uploadedAfter="+url.QueryEscape(h.Clock.Now().Add(-time.Hour).Format(time.RFC3339))+
			"&uploadedBefore="+url.QueryEscape(h.Clock.Now().Add(time.Hour).Format(time.RFC3339))+
			"&sort=date",
		"",
		nil,
	)
	require.Equal(t, http.StatusOK, filtered.status, string(filtered.raw))
	assert.Len(t, list(t, filtered.body["items"]), 2, "videos only")

	none := h.do(
		t,
		http.MethodGet,
		"/search?q=astronomy&hasCaptions=true&minResolution=720p",
		"",
		nil,
	)
	require.Equal(t, http.StatusOK, none.status)
	assert.Empty(t, list(t, none.body["items"]))
}

func TestSearchPagesAndValidation(t *testing.T) {
	h := newHarness(t)
	for range 3 {
		h.PublishVideo(t, uuid.NewV7(), "Origami crane", "")
	}

	first := h.do(t, http.MethodGet, "/search?q=origami&limit=2", "", nil)
	require.Equal(t, http.StatusOK, first.status)
	require.Len(t, list(t, first.body["items"]), 2)
	cursor := first.body["nextCursor"].(string)

	second := h.do(t, http.MethodGet, "/search?q=origami&limit=2&cursor="+cursor, "", nil)
	require.Equal(t, http.StatusOK, second.status, string(second.raw))
	assert.Len(t, list(t, second.body["items"]), 1)

	views := services.EncodeCursor(&models.Cursor{Key: "0.5", ID: uuid.NewV7().String()})
	for _, path := range []string{
		"/search",
		"/search?q=",
		"/search?q=x&limit=51",
		"/search?q=x&type=song",
		"/search?q=x&sort=best",
		"/search?q=x&minResolution=8k",
		"/search?q=x&cursor=nope",
		"/search?q=x&sort=views&cursor=" + views,
	} {
		assert.Equal(
			t,
			http.StatusUnprocessableEntity,
			h.do(t, http.MethodGet, path, "", nil).status,
			path,
		)
	}
}

// A video hidden after it was indexed is not returned over HTTP either.
func TestHiddenVideoOverHTTP(t *testing.T) {
	h := newHarness(t)
	video := h.PublishVideo(t, uuid.NewV7(), "Private diary", "")
	searchtest.Apply(t, h.Env, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
			OccurredAt: h.At(time.Second),
		}, h.Service.OnVideoVisibilityChanged)

	res := h.do(t, http.MethodGet, "/search?q=diary", "", nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Empty(t, list(t, res.body["items"]))
}

func TestSearchDegraded(t *testing.T) {
	h := newHarness(t)
	owner := uuid.NewV7()
	channel := h.CreateChannel(t, owner, "@tides", "Tides")
	h.PublishVideo(t, channel, "Tides explained", "Moon and sea")
	h.CreatePlaylist(t, owner, channel, "Tides")
	h.Video.Err = searchtest.ErrDown
	h.Users.Err = searchtest.ErrDown
	h.Playlists.Err = searchtest.ErrDown

	res := h.do(t, http.MethodGet, "/search?q=tides", "", nil)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.ElementsMatch(t, []any{"video", "users", "playlists"}, res.body["degraded"])
	for _, it := range list(t, res.body["items"]) {
		m := obj(t, it)
		inner := obj(t, m[m["type"].(string)])
		assert.NotEmpty(t, inner["title"], "served from the index")
	}
}

func TestSuggestOverHTTP(t *testing.T) {
	h := newHarness(t)
	h.PublishVideo(t, uuid.NewV7(), "Pottery wheel", "")
	h.PublishVideo(t, uuid.NewV7(), "Pottery glaze", "")
	for _, q := range []string{"pottery wheel", "pottery wheel", "pottery glaze"} {
		require.Equal(
			t,
			http.StatusOK,
			h.do(t, http.MethodGet, "/search?q="+url.QueryEscape(q), "", nil).status,
		)
	}

	anon := h.do(t, http.MethodGet, "/search/suggest?q=pot", "", nil)
	require.Equal(t, http.StatusOK, anon.status)
	assert.Equal(t, []any{"pottery wheel", "pottery glaze"}, anon.body["items"])
	assert.Equal(t, false, anon.body["personalised"])

	token := h.tokens.Issue(uuid.NewV7())
	signed := h.do(t, http.MethodGet, "/search/suggest?q=pot&limit=5", token, nil)
	require.Equal(t, http.StatusOK, signed.status)
	assert.Equal(t, []any{"pottery glaze", "pottery wheel"}, signed.body["items"])
	assert.Equal(t, true, signed.body["personalised"])

	h.Recommendations.Err = errors.New("down")
	late := h.do(t, http.MethodGet, "/search/suggest?q=pot", token, nil)
	require.Equal(t, http.StatusOK, late.status, "a failed ranking is still a 200")
	assert.Equal(t, false, late.body["personalised"])

	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/search/suggest?q=pot&limit=21", "", nil).status)
	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/search/suggest", "", nil).status)
	forged := h.do(t, http.MethodGet, "/search/suggest?q=pot", "forged", nil)
	require.Equal(
		t,
		http.StatusOK,
		forged.status,
		"optional auth: a bad token is served anonymously",
	)
	assert.Equal(t, false, forged.body["personalised"])
}

func TestReindexOverHTTP(t *testing.T) {
	h := newHarness(t)
	op := h.tokens.Issue(h.operator)
	user := h.tokens.Issue(uuid.NewV7())

	assert.Equal(
		t,
		http.StatusUnauthorized,
		h.do(t, http.MethodPost, "/search/reindex", "", nil).status,
	)
	assert.Equal(
		t,
		http.StatusForbidden,
		h.do(t, http.MethodPost, "/search/reindex", user, nil).status,
	)

	whole := h.do(t, http.MethodPost, "/search/reindex", op, nil)
	require.Equal(t, http.StatusAccepted, whole.status, string(whole.raw))
	assert.Equal(t, "queued", whole.body["state"])
	assert.NotContains(t, whole.body, "type", "no body rebuilds every type")
	assert.NotEmpty(t, whole.body["id"])

	assert.Equal(t, http.StatusConflict,
		h.do(t, http.MethodPost, "/search/reindex", op, map[string]any{"type": "video"}).status)

	_, err := h.Service.ReindexOnce(t.Context())
	require.NoError(t, err)

	part := h.do(t, http.MethodPost, "/search/reindex", op, map[string]any{
		"type": "playlist", "since": h.Clock.Now().Format(time.RFC3339),
	})
	require.Equal(t, http.StatusAccepted, part.status, string(part.raw))
	assert.Equal(t, "playlist", part.body["type"])
	_, err = h.Service.ReindexOnce(t.Context())
	require.NoError(t, err)

	empty := h.do(t, http.MethodPost, "/search/reindex", op, map[string]any{})
	assert.Equal(t, http.StatusAccepted, empty.status, "an empty body rebuilds everything")

	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodPost, "/search/reindex", op, map[string]any{"type": "song"}).status)
	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodPost, "/search/reindex", op, "{").status)
}

func TestIndexDocumentOverHTTP(t *testing.T) {
	h := newHarness(t)
	op := h.tokens.Issue(h.operator)
	video := h.PublishVideo(t, uuid.NewV7(), "Sailing knots", "Bowline", "rope")
	h.Engagement.Set(video.String(), 4, 1)

	path := "/search/index/" + video.String()
	assert.Equal(t, http.StatusUnauthorized, h.do(t, http.MethodGet, path, "", nil).status)
	assert.Equal(t, http.StatusForbidden,
		h.do(t, http.MethodGet, path, h.tokens.Issue(uuid.NewV7()), nil).status)

	res := h.do(t, http.MethodGet, path, op, nil)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.Equal(t, video.String(), res.body["id"])
	assert.Equal(t, "video", res.body["type"])
	assert.Contains(t, res.body["text"], "'sail'")
	signals := obj(t, res.body["signals"])
	assert.EqualValues(t, 60, signals["durationSeconds"])
	assert.EqualValues(t, 0, signals["ageRestricted"])
	assert.Contains(t, signals, "views")
	assert.NotEmpty(t, res.body["lastEventId"])
	assert.NotEmpty(t, res.body["lastEventAt"])
	assert.NotEmpty(t, res.body["indexedAt"])

	channel := h.CreateChannel(t, uuid.NewV7(), "@sailing", "Sailing")
	res = h.do(t, http.MethodGet, "/search/index/"+channel.String(), op, nil)
	require.Equal(t, http.StatusOK, res.status, string(res.raw))
	assert.NotContains(t, obj(t, res.body["signals"]), "ageRestricted", "a video's flag only")

	assert.Equal(t, http.StatusNotFound,
		h.do(t, http.MethodGet, "/search/index/"+uuid.NewV7().String(), op, nil).status)
	assert.Equal(t, http.StatusUnprocessableEntity,
		h.do(t, http.MethodGet, "/search/index/junk", op, nil).status)
}

// A document with every optional signal set reports them all.
func TestIndexDocumentSignals(t *testing.T) {
	h := newHarness(t)
	video := h.PublishVideo(t, uuid.NewV7(), "Signals", "")
	_, err := h.DB.Exec(`update search.documents set has_captions = true, max_resolution = 1080,
		age_restricted = true where entity_id = $1`, video.String())
	require.NoError(t, err)

	res := h.do(t, http.MethodGet, "/search/index/"+video.String(), h.tokens.Issue(h.operator), nil)
	require.Equal(t, http.StatusOK, res.status)
	signals := obj(t, res.body["signals"])
	assert.EqualValues(t, 1, signals["hasCaptions"])
	assert.EqualValues(t, 1080, signals["maxResolution"])
	assert.EqualValues(t, 1, signals["ageRestricted"])

	_, err = h.DB.Exec(`update search.documents set has_captions = false where entity_id = $1`,
		video.String())
	require.NoError(t, err)
	res = h.do(t, http.MethodGet, "/search/index/"+video.String(), h.tokens.Issue(h.operator), nil)
	assert.EqualValues(t, 0, obj(t, res.body["signals"])["hasCaptions"])
}

func TestServerErrors(t *testing.T) {
	h := newHarness(t)
	op := h.tokens.Issue(h.operator)
	require.NoError(t, h.DB.Close())

	assert.Equal(
		t,
		http.StatusInternalServerError,
		h.do(t, http.MethodGet, "/search?q=x", "", nil).status,
	)
	assert.Equal(t, http.StatusInternalServerError,
		h.do(t, http.MethodGet, "/search/suggest?q=x", "", nil).status)
	assert.Equal(t, http.StatusInternalServerError,
		h.do(t, http.MethodPost, "/search/reindex", op, nil).status)
	assert.Equal(t, http.StatusInternalServerError,
		h.do(t, http.MethodGet, "/search/index/"+uuid.NewV7().String(), op, nil).status)
}

func TestProblemPassesUnknownErrors(t *testing.T) {
	boom := errors.New("boom")
	assert.Equal(t, boom, api.Problem(boom, "x", 1))

	var p *apierr.Problem
	require.ErrorAs(t, api.Problem(models.ErrReindexRunning, "", nil), &p)
	assert.Equal(t, http.StatusConflict, p.StatusCode())
}

// Called directly without a caller, the operator endpoints refuse.
func TestOperatorEndpointsRequireACaller(t *testing.T) {
	s := api.NewService(nil, func(uuid.UUID) bool { return true })

	_, err := s.Reindex(t.Context(), api.ReindexRequest{})
	var p *apierr.Problem
	require.ErrorAs(t, err, &p)
	assert.Equal(t, http.StatusUnauthorized, p.StatusCode())

	_, err = s.GetIndexDocument(t.Context(), api.GetIndexDocumentRequest{})
	require.ErrorAs(t, err, &p)
	assert.Equal(t, http.StatusUnauthorized, p.StatusCode())
}
