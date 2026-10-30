package api

import (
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

	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/feed/models"
	"github.com/franco-grobler/streamy-backend/internal/feed/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

var epoch = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

type tokens map[string]uuid.UUID

func (v tokens) VerifyToken(token string) (*jwt.Claims, error) {
	id, ok := v[token]
	if !ok {
		return nil, errors.New("bad token")
	}

	return &jwt.Claims{
		Type:             jwt.Access,
		RegisteredClaims: jwtlib.RegisteredClaims{Subject: id.String()},
	}, nil
}

// pages is a fake Pages recording the requests it gets.
type pages struct {
	page     *models.Page
	err      error
	requests []services.Request
	written  []string
	writeErr error
}

func (p *pages) Build(_ context.Context, r services.Request) (*models.Page, error) {
	p.requests = append(p.requests, r)
	return p.page, p.err
}

func (p *pages) Suppress(
	_ context.Context,
	viewer uuid.UUID,
	video, channel *uuid.UUID,
) (*services.Suppression, error) {
	p.written = append(p.written, "set:"+viewer.String())
	if p.writeErr != nil {
		return nil, p.writeErr
	}
	if (video == nil) == (channel == nil) {
		return nil, services.ErrInvalidTarget
	}

	return &services.Suppression{VideoID: video, ChannelID: channel, CreatedAt: epoch}, nil
}

func (p *pages) Unsuppress(_ context.Context, viewer uuid.UUID, video, channel *uuid.UUID) error {
	p.written = append(p.written, "clear:"+viewer.String())
	if p.writeErr != nil {
		return p.writeErr
	}
	if (video == nil) == (channel == nil) {
		return services.ErrInvalidTarget
	}

	return nil
}

type env struct {
	server *httptest.Server
	pages  *pages
	viewer uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{pages: &pages{page: &models.Page{Cards: []models.Card{}}}, viewer: uuid.NewV7()}
	e.server = httptest.NewServer(
		NewServer(NewService(e.pages), authn.New(tokens{"viewer": e.viewer}, "")),
	)
	t.Cleanup(e.server.Close)

	return e
}

func (e *env) do(t *testing.T, method, path, token, body string) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.server.URL+path, reader)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	}

	return resp.StatusCode, out
}

func ptr[T any](v T) *T { return &v }

func TestHomeRendersCardsAndMapsSources(t *testing.T) {
	e := newEnv(t)
	channel := uuid.NewV7()
	full := models.Card{
		VideoID:          uuid.NewV7(),
		Title:            "Full",
		Description:      "d",
		ChannelID:        &channel,
		ChannelTitle:     "C",
		ChannelAvatarURL: "https://a.test/c",
		ThumbnailURL:     "https://a.test/t",
		DurationSeconds: ptr(
			int32(61),
		),
		PublishedAt:      &epoch,
		Views:            ptr(int64(0)),
		Likes:            ptr(int64(2)),
		CommentCount:     ptr(int64(3)),
		ViewerRating:     "like",
		ViewerSubscribed: ptr(false),
		Source:           models.SourceCovisitation,
	}
	e.pages.page = &models.Page{
		NextCursor: "next",
		Degraded:   []models.Provider{models.ProviderUsers},
		Cards: []models.Card{
			full,
			{VideoID: uuid.NewV7(), Source: models.SourceAffinity},
			{VideoID: uuid.NewV7(), Source: models.SourceFresh},
			{VideoID: uuid.NewV7(), Source: models.SourceSubscriptions},
			{VideoID: uuid.NewV7(), Source: models.SourceTrending},
		},
	}

	code, body := e.do(t, "GET", "/feed/home", "", "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "next", body["nextCursor"])
	assert.Equal(t, []any{"users"}, body["degraded"])
	items := body["items"].([]any)
	require.Len(t, items, 5)
	first := items[0].(map[string]any)
	assert.Equal(t, "related", first["source"], "co-visitation is the API's related")
	assert.InDelta(t, 0, first["views"], 0, "a real zero is present")
	assert.Equal(t, false, first["viewerSubscribed"])
	assert.Equal(t, "like", first["viewerRating"])
	assert.Equal(t, channel.String(), first["channelId"])
	bare := items[1].(map[string]any)
	assert.NotContains(t, bare, "source", "affinity has no API counterpart")
	assert.NotContains(t, bare, "views", "absent, not zero")
	assert.NotContains(t, bare, "viewerRating")
	assert.Equal(t, "recent", items[2].(map[string]any)["source"])
	assert.Equal(t, "subscriptions", items[3].(map[string]any)["source"])
	assert.Equal(t, "trending", items[4].(map[string]any)["source"])

	r := e.pages.requests[0]
	assert.Equal(t, models.SurfaceHome, r.Surface)
	assert.Nil(t, r.Viewer, "anonymous")
	assert.Equal(t, 30, r.Limit, "the spec's default")

	code, _ = e.do(t, "GET", "/feed/home?limit=5&cursor=abc", "viewer", "")
	require.Equal(t, http.StatusOK, code)
	r = e.pages.requests[1]
	assert.Equal(t, e.viewer, *r.Viewer)
	assert.Equal(t, 5, r.Limit)
	assert.Equal(t, "abc", r.Cursor)

	code, _ = e.do(t, "GET", "/feed/home", "forged", "")
	assert.Equal(t, http.StatusOK, code, "a bad token on an optional endpoint is anonymous")
	assert.Nil(t, e.pages.requests[2].Viewer)

	code, _ = e.do(t, "GET", "/feed/home?limit=51", "", "")
	assert.Equal(t, http.StatusUnprocessableEntity, code)
}

func TestFeedFailures(t *testing.T) {
	e := newEnv(t)
	for err, want := range map[error]int{
		services.ErrRankingUnavailable: http.StatusServiceUnavailable,
		services.ErrInvalidCursor:      http.StatusUnprocessableEntity,
		errors.New("bug"):              http.StatusInternalServerError,
	} {
		e.pages.err = err
		code, _ := e.do(t, "GET", "/feed/home", "", "")
		assert.Equal(t, want, code, err.Error())
	}
}

func TestSubscriptionsNeedASignedInViewer(t *testing.T) {
	e := newEnv(t)
	code, _ := e.do(t, "GET", "/feed/subscriptions", "", "")
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = e.do(t, "GET", "/feed/subscriptions?limit=10", "viewer", "")
	require.Equal(t, http.StatusOK, code)
	r := e.pages.requests[0]
	assert.Equal(t, models.SurfaceSubscriptions, r.Surface)
	assert.Equal(t, e.viewer, *r.Viewer)
	assert.Equal(t, 10, r.Limit)

	e.pages.err = services.ErrRankingUnavailable
	code, _ = e.do(t, "GET", "/feed/subscriptions", "viewer", "")
	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestTrending(t *testing.T) {
	e := newEnv(t)
	category := uuid.NewV7()
	code, _ := e.do(t, "GET", "/feed/trending?region=gb&categoryId="+category.String(), "", "")
	require.Equal(t, http.StatusOK, code)
	r := e.pages.requests[0]
	assert.Equal(t, models.SurfaceTrending, r.Surface)
	assert.Equal(t, "GB", r.Region)
	assert.Equal(t, category, *r.Category)

	code, _ = e.do(t, "GET", "/feed/trending", "viewer", "")
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, e.pages.requests[1].Region, "recommendations picks the caller's region")
	assert.Nil(t, e.pages.requests[1].Category)

	code, _ = e.do(t, "GET", "/feed/trending?region=GBR", "", "")
	assert.Equal(t, http.StatusUnprocessableEntity, code)
}

func TestRelated(t *testing.T) {
	e := newEnv(t)
	seed := uuid.NewV7()
	code, _ := e.do(t, "GET", "/videos/"+seed.String()+"/related", "", "")
	require.Equal(t, http.StatusOK, code)
	r := e.pages.requests[0]
	assert.Equal(t, models.SurfaceRelated, r.Surface)
	assert.Equal(t, seed, *r.Seed)
	assert.Equal(t, 20, r.Limit, "the spec's default for related")

	e.pages.err = services.ErrNotFound
	code, body := e.do(t, "GET", "/videos/"+seed.String()+"/related", "viewer", "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.NotNil(t, body)

	code, _ = e.do(t, "GET", "/videos/not-a-uuid/related", "", "")
	assert.Equal(t, http.StatusUnprocessableEntity, code)
}

func TestNotInterested(t *testing.T) {
	e := newEnv(t)
	video, channel := uuid.NewV7(), uuid.NewV7()

	code, _ := e.do(t, "POST", "/feed/not-interested", "", `{"videoId":"`+video.String()+`"}`)
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = e.do(t, "DELETE", "/feed/not-interested?videoId="+video.String(), "", "")
	assert.Equal(t, http.StatusUnauthorized, code)

	code, body := e.do(
		t,
		"POST",
		"/feed/not-interested",
		"viewer",
		`{"videoId":"`+video.String()+`"}`,
	)
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, video.String(), body["videoId"])
	assert.NotContains(t, body, "channelId")
	assert.Equal(t, epoch.Format(time.RFC3339), body["createdAt"])

	code, body = e.do(
		t,
		"POST",
		"/feed/not-interested",
		"viewer",
		`{"channelId":"`+channel.String()+`"}`,
	)
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, channel.String(), body["channelId"])

	code, _ = e.do(t, "POST", "/feed/not-interested", "viewer", `{}`)
	assert.Equal(t, http.StatusBadRequest, code, "neither")
	code, _ = e.do(t, "POST", "/feed/not-interested", "viewer",
		`{"videoId":"`+video.String()+`","channelId":"`+channel.String()+`"}`)
	assert.Equal(t, http.StatusBadRequest, code, "both")

	code, _ = e.do(t, "DELETE", "/feed/not-interested?channelId="+channel.String(), "viewer", "")
	assert.Equal(t, http.StatusNoContent, code)
	code, _ = e.do(t, "DELETE", "/feed/not-interested", "viewer", "")
	assert.Equal(t, http.StatusBadRequest, code)

	e.pages.writeErr = services.ErrSuppressionUnavailable
	code, _ = e.do(t, "POST", "/feed/not-interested", "viewer", `{"videoId":"`+video.String()+`"}`)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	code, _ = e.do(t, "DELETE", "/feed/not-interested?videoId="+video.String(), "viewer", "")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Contains(t, e.pages.written, "set:"+e.viewer.String())
}
