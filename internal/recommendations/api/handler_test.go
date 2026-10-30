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

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

var epoch = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

var music = uuid.MustParse("01928000-0000-7000-8000-000000000003")

// tokens maps test bearer tokens to users, verified by the real
// authenticator, so an unknown token gets the production 401.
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

type store struct {
	signals  map[uuid.UUID]*models.Signals
	resets   []uuid.UUID
	snapshot *models.TrendingSnapshot
	err      error
}

func (s *store) Signals(
	_ context.Context,
	viewers []uuid.UUID,
	_ time.Time,
) (map[uuid.UUID]*models.Signals, error) {
	out := map[uuid.UUID]*models.Signals{}
	for _, v := range viewers {
		out[v] = &models.Signals{ViewerID: v}
		if sig, ok := s.signals[v]; ok {
			out[v] = sig
		}
	}

	return out, s.err
}

func (s *store) ResetSignals(_ context.Context, viewer uuid.UUID, _ time.Time) error {
	if s.err != nil {
		return s.err
	}
	s.resets = append(s.resets, viewer)
	delete(s.signals, viewer)

	return nil
}

func (s *store) Snapshot(
	_ context.Context,
	region string,
	_ *uuid.UUID,
) (*models.TrendingSnapshot, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.snapshot == nil || s.snapshot.Region != region {
		return nil, models.ErrNotFound
	}

	return s.snapshot, nil
}

type explainer struct {
	ex  *services.Explanation
	err error
}

func (e explainer) Explain(context.Context, uuid.UUID, *uuid.UUID) (*services.Explanation, error) {
	return e.ex, e.err
}

type profiles struct {
	list []models.Profile
	err  error
}

func (p *profiles) List(context.Context) ([]models.Profile, error) { return p.list, p.err }

func (p *profiles) Activate(_ context.Context, name string) (*models.Profile, error) {
	if p.err != nil {
		return nil, p.err
	}
	for i := range p.list {
		if p.list[i].Name == name {
			p.list[i].Active = true
			return &p.list[i], nil
		}
	}

	return nil, models.ErrNotFound
}

type scheduler struct {
	job *models.Job
	err error
}

func (s scheduler) Enqueue(context.Context, models.JobKind, string) (*models.Job, error) {
	return s.job, s.err
}

type env struct {
	server   *httptest.Server
	store    *store
	ex       *explainer
	profiles *profiles
	sched    *scheduler
	viewer   uuid.UUID
	operator uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{
		store:    &store{signals: map[uuid.UUID]*models.Signals{}},
		ex:       &explainer{},
		profiles: &profiles{},
		sched:    &scheduler{},
		viewer:   uuid.NewV7(),
		operator: uuid.NewV7(),
	}
	cfg := recommendations.Config{
		Operators:  []string{e.operator.String()},
		Categories: []recommendations.Category{{ID: music.String(), Label: "Music"}},
	}
	cfg.ApplyDefaults()
	auth := authn.New(tokens{"viewer": e.viewer, "operator": e.operator}, "")
	svc := NewService(cfg, e.ex, e.profiles, e.store, e.sched, func() time.Time { return epoch })
	e.server = httptest.NewServer(NewServer(svc, auth))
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
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	if len(raw) > 0 {
		require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	}

	return resp.StatusCode, out
}

func TestOwnSignals(t *testing.T) {
	e := newEnv(t)
	channel := uuid.NewV7()
	seen := epoch.Add(-time.Hour)
	e.store.signals[e.viewer] = &models.Signals{
		Region:     "GB",
		UpdatedAt:  &seen,
		Categories: []models.Affinity{{ID: music, Weight: 1, LastSeenAt: seen}},
		Channels:   []models.Affinity{{ID: channel, Weight: 0.5, LastSeenAt: seen}},
	}

	code, _ := e.do(t, "GET", "/recommendations/me/signals", "", "")
	assert.Equal(t, http.StatusUnauthorized, code)

	code, body := e.do(t, "GET", "/recommendations/me/signals", "viewer", "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, body["cold"])
	assert.Equal(t, "GB", body["region"])
	cats := body["categories"].([]any)
	require.Len(t, cats, 1)
	assert.Equal(t, "Music", cats[0].(map[string]any)["label"], "categories are labelled")
	assert.Equal(t, music.String(), cats[0].(map[string]any)["categoryId"])
	chans := body["channels"].([]any)
	assert.Equal(t, channel.String(), chans[0].(map[string]any)["channelId"])
	assert.NotContains(t, chans[0], "label", "channel names are not this module's")
	assert.InDelta(t, 0.5, chans[0].(map[string]any)["weight"], 1e-6)

	code, body = e.do(t, "DELETE", "/recommendations/me/signals", "viewer", "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, body["cold"], "the reset is visible at once")
	assert.Equal(t, []uuid.UUID{e.viewer}, e.store.resets)

	e.store.err = errors.New("down")
	code, _ = e.do(t, "GET", "/recommendations/me/signals", "viewer", "")
	assert.Equal(t, http.StatusInternalServerError, code)
	code, _ = e.do(t, "DELETE", "/recommendations/me/signals", "viewer", "")
	assert.Equal(t, http.StatusInternalServerError, code)
}

func TestOperatorEndpointsRefuseViewers(t *testing.T) {
	e := newEnv(t)
	for _, r := range []struct{ method, path, body string }{
		{"GET", "/recommendations/trending?region=ZZ", ""},
		{"GET", "/recommendations/profiles", ""},
		{"PUT", "/recommendations/profiles/active", `{"name":"default"}`},
		{"POST", "/recommendations/recompute", `{"job":"trending"}`},
		{"GET", "/recommendations/explain?videoId=" + uuid.NewV7().String(), ""},
	} {
		code, _ := e.do(t, r.method, r.path, "", r.body)
		assert.Equal(t, http.StatusUnauthorized, code, r.path)
		code, _ = e.do(t, r.method, r.path, "viewer", r.body)
		assert.Equal(t, http.StatusForbidden, code, r.path)
	}
}

func TestTrendingSnapshot(t *testing.T) {
	e := newEnv(t)
	video := uuid.NewV7()
	e.store.snapshot = &models.TrendingSnapshot{
		Region: "ZZ", ComputedAt: epoch,
		Items: []models.TrendingEntry{{VideoID: video, Rank: 1, Score: 2.5, Velocity: 0.25}},
	}

	code, body := e.do(t, "GET", "/recommendations/trending?region=zz", "operator", "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "ZZ", body["region"])
	items := body["items"].([]any)
	require.Len(t, items, 1)
	assert.Equal(t, video.String(), items[0].(map[string]any)["videoId"])
	assert.InDelta(t, 0.25, items[0].(map[string]any)["velocity"], 1e-6)
	assert.NotContains(t, body, "categoryId")

	code, body = e.do(
		t,
		"GET",
		"/recommendations/trending?region=ZZ&categoryId="+music.String(),
		"operator",
		"",
	)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, music.String(), body["categoryId"])

	code, _ = e.do(t, "GET", "/recommendations/trending?region=GB", "operator", "")
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, "GET", "/recommendations/trending?region=GBR", "operator", "")
	assert.Equal(t, http.StatusUnprocessableEntity, code, "validated by the generated server")
	e.store.err = errors.New("down")
	code, _ = e.do(t, "GET", "/recommendations/trending?region=ZZ", "operator", "")
	assert.Equal(t, http.StatusInternalServerError, code)
}

func TestProfiles(t *testing.T) {
	e := newEnv(t)
	e.profiles.list = []models.Profile{
		{
			Name:              "default",
			Description:       "d",
			Active:            true,
			CandidatePoolSize: 200,
			Weights: models.Weights{
				Recency:          1,
				DiversityPenalty: 0.3,
			},
			CreatedAt: epoch,
			UpdatedAt: epoch,
		},
		{Name: "popular", CandidatePoolSize: 100, Weights: models.Weights{Popularity: 2}},
	}
	code, body := e.do(t, "GET", "/recommendations/profiles", "operator", "")
	require.Equal(t, http.StatusOK, code)
	items := body["items"].([]any)
	require.Len(t, items, 2)
	first := items[0].(map[string]any)
	assert.Equal(t, true, first["active"])
	assert.Equal(t, "d", first["description"])
	assert.InDelta(t, 0.3, first["weights"].(map[string]any)["diversityPenalty"], 1e-6)
	assert.InDelta(t, 200, first["candidatePoolSize"], 0)
	assert.NotContains(t, items[1], "description")

	code, body = e.do(
		t,
		"PUT",
		"/recommendations/profiles/active",
		"operator",
		`{"name":"popular"}`,
	)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "popular", body["name"])
	assert.Equal(t, true, body["active"])

	code, _ = e.do(t, "PUT", "/recommendations/profiles/active", "operator", `{"name":"nope"}`)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, "PUT", "/recommendations/profiles/active", "operator", `{}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)

	e.profiles.err = errors.New("down")
	code, _ = e.do(t, "GET", "/recommendations/profiles", "operator", "")
	assert.Equal(t, http.StatusInternalServerError, code)
	code, _ = e.do(t, "PUT", "/recommendations/profiles/active", "operator", `{"name":"popular"}`)
	assert.Equal(t, http.StatusInternalServerError, code)
}

func TestRecompute(t *testing.T) {
	e := newEnv(t)
	rows := int64(9)
	expires := epoch.Add(time.Minute)
	job := &models.Job{
		ID: uuid.NewV7(), Kind: models.JobTrending, Region: "ZZ", State: "queued",
	}
	e.sched.job = job
	code, body := e.do(
		t,
		"POST",
		"/recommendations/recompute",
		"operator",
		`{"job":"trending","region":"zz"}`,
	)
	require.Equal(t, http.StatusAccepted, code)
	assert.Equal(t, job.ID.String(), body["id"])
	assert.Equal(t, "queued", body["state"])
	assert.NotContains(t, body, "rowsWritten")

	done := *job
	done.State, done.RowsWritten, done.LeaseExpiresAt = "running", &rows, &expires
	done.StartedAt, done.CompletedAt, done.FailureReason = &epoch, &epoch, "boom"
	e.sched.job, e.sched.err = &done, models.ErrJobActive
	code, body = e.do(t, "POST", "/recommendations/recompute", "operator", `{"job":"trending"}`)
	require.Equal(t, http.StatusConflict, code)
	assert.Equal(t, job.ID.String(), body["id"])
	assert.Equal(t, "running", body["state"])

	e.sched.job, e.sched.err = &done, nil
	code, body = e.do(t, "POST", "/recommendations/recompute", "operator", `{"job":"decay"}`)
	require.Equal(t, http.StatusAccepted, code)
	assert.InDelta(t, 9, body["rowsWritten"], 0)
	assert.Equal(t, "boom", body["failureReason"])

	code, _ = e.do(t, "POST", "/recommendations/recompute", "operator", `{"job":"everything"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	e.sched.err = errors.New("down")
	code, _ = e.do(t, "POST", "/recommendations/recompute", "operator", `{"job":"decay"}`)
	assert.Equal(t, http.StatusInternalServerError, code)
}

func TestExplain(t *testing.T) {
	e := newEnv(t)
	video, viewer := uuid.NewV7(), uuid.NewV7()
	e.ex.ex = &services.Explanation{
		VideoID: video, ViewerID: &viewer, Score: 1.5, Profile: "default",
		Sources:    []models.Source{models.SourceFresh, models.SourceAffinity},
		Components: services.Components{Recency: 0.5, Affinity: 0.5, Diversity: 0},
		Weights:    models.Weights{Recency: 1, Affinity: 2},
		Suppressed: true,
	}
	path := "/recommendations/explain?videoId=" + video.String() + "&viewerId=" + viewer.String()
	code, body := e.do(t, "GET", path, "operator", "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, viewer.String(), body["viewerId"])
	assert.Equal(t, []any{"fresh", "affinity"}, body["sources"])
	assert.Equal(t, true, body["suppressed"])
	comps := body["components"].([]any)
	require.Len(t, comps, 5)
	aff := comps[2].(map[string]any)
	assert.Equal(t, "affinity", aff["name"])
	assert.InDelta(t, 1, aff["weighted"], 1e-6)

	e.ex.ex.Cold = true
	code, body = e.do(t, "GET", path, "operator", "")
	require.Equal(t, http.StatusOK, code)
	assert.NotContains(t, body, "viewerId", "absent for a cold viewer")

	e.ex.err = models.ErrNotFound
	code, _ = e.do(t, "GET", path, "operator", "")
	assert.Equal(t, http.StatusNotFound, code)
	e.ex.err = errors.New("down")
	code, _ = e.do(t, "GET", path, "operator", "")
	assert.Equal(t, http.StatusInternalServerError, code)
	code, _ = e.do(t, "GET", "/recommendations/explain", "operator", "")
	assert.Equal(t, http.StatusUnprocessableEntity, code)
}
