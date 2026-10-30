package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/transcode"
	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

// tokens maps test bearer tokens to callers.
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

func (v tokens) authenticator() *authn.Authenticator { return authn.New(v, "") }

// fakeJobs is an in-memory job store.
type fakeJobs struct {
	jobs       map[uuid.UUID]*models.Job
	enqueued   []models.NewJob
	err        error
	enqueueErr error
}

func (f *fakeJobs) Enqueue(
	_ context.Context,
	_ *sql.Tx,
	n models.NewJob,
) (*models.Job, bool, error) {
	if f.enqueueErr != nil {
		return nil, false, f.enqueueErr
	}
	f.enqueued = append(f.enqueued, n)
	for _, j := range f.jobs {
		if j.VideoID == n.VideoID && (!n.Force || !j.State.Terminal()) {
			return j, false, nil
		}
	}
	j := &models.Job{
		ID: uuid.NewV7(), VideoID: n.VideoID, SourceKey: n.SourceKey, Profiles: n.Profiles,
		State: models.JobQueued, CreatedAt: time.Now(),
	}
	f.jobs[j.ID] = j

	return j, true, nil
}

func (f *fakeJobs) Get(_ context.Context, id uuid.UUID) (*models.Job, error) {
	if j, ok := f.jobs[id]; ok {
		return j, nil
	}

	return nil, models.ErrNotFound
}

func (f *fakeJobs) Latest(_ context.Context, videoID uuid.UUID) (*models.Job, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, j := range f.jobs {
		if j.VideoID == videoID {
			return j, nil
		}
	}

	return nil, models.ErrNotFound
}

func (f *fakeJobs) LatestCompleted(context.Context, uuid.UUID) (*models.Job, error) {
	return nil, models.ErrNotFound
}

func (f *fakeJobs) Cancel(_ context.Context, id uuid.UUID, reason string) (*models.Job, error) {
	j, ok := f.jobs[id]
	if !ok {
		return nil, models.ErrNotFound
	}
	if j.State.Terminal() {
		return nil, models.ErrFinished
	}
	j.State, j.Failure = models.JobFailed, reason

	return j, nil
}

func (f *fakeJobs) Queue(context.Context, int) (*models.Queue, error) {
	if f.err != nil {
		return nil, f.err
	}
	now := time.Now()
	var inflight []models.Job
	for _, j := range f.jobs {
		if !j.State.Terminal() && j.State != models.JobQueued {
			inflight = append(inflight, *j)
		}
	}

	return &models.Queue{
		Depth:          2,
		InFlight:       int64(len(inflight)),
		OldestQueuedAt: &now,
		Jobs:           inflight,
	}, nil
}

func (f *fakeJobs) DepthByProfile(context.Context) (map[string]int64, error) { return nil, nil }

type harness struct {
	server   http.Handler
	jobs     *fakeJobs
	store    *blob.Local
	operator uuid.UUID
	woken    int
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	store, err := blob.NewLocal(t.TempDir(), "http://blob.test", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	h := &harness{
		jobs:     &fakeJobs{jobs: map[uuid.UUID]*models.Job{}},
		store:    store,
		operator: uuid.NewV7(),
	}
	config := transcode.Config{
		Operators: []string{h.operator.String()},
		Ladder: []transcode.Profile{
			{Name: "240p", Width: 426, Height: 240, VideoBitrate: 1, AudioBitrate: 1},
			{Name: "720p", Width: 1280, Height: 720, VideoBitrate: 1, AudioBitrate: 1},
		},
	}
	config.ApplyDefaults()

	svc := NewService(config, h.jobs, store, func() int64 { return 1 }, func() { h.woken++ })
	h.server = NewServer(
		svc,
		tokens{"operator": h.operator, "viewer": uuid.NewV7()}.authenticator(),
	)

	return h
}

func (h *harness) do(t *testing.T, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.server.ServeHTTP(rec, req)

	return rec
}

func (h *harness) source(t *testing.T, key string) {
	t.Helper()
	_, err := h.store.Put(
		context.Background(),
		key,
		strings.NewReader("x"),
		blob.PutOptions{Size: -1},
	)
	require.NoError(t, err)
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())

	return out
}

func TestOperatorEndpointsRefuseOthers(t *testing.T) {
	h := newHarness(t)
	id := uuid.NewV7().String()

	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/transcode/jobs", `{"videoId":"` + id + `"}`},
		{"GET", "/transcode/jobs/" + id, ""},
		{"POST", "/transcode/jobs/" + id + "/cancel", ""},
		{"GET", "/transcode/queue", ""},
	} {
		assert.Equal(
			t,
			http.StatusUnauthorized,
			h.do(t, tc.method, tc.path, "", tc.body).Code,
			tc.path,
		)
		assert.Equal(
			t,
			http.StatusUnauthorized,
			h.do(t, tc.method, tc.path, "forged", tc.body).Code,
			tc.path,
		)
		assert.Equal(
			t,
			http.StatusForbidden,
			h.do(t, tc.method, tc.path, "viewer", tc.body).Code,
			tc.path,
		)
	}
}

func TestCreateJob(t *testing.T) {
	h := newHarness(t)
	videoID := uuid.NewV7()

	// No source anywhere.
	rec := h.do(t, "POST", "/transcode/jobs", "operator", `{"videoId":"`+videoID.String()+`"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	h.source(t, blob.Keys.Source(videoID.String()))
	rec = h.do(t, "POST", "/transcode/jobs", "operator", `{"videoId":"`+videoID.String()+`"}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	body := decode(t, rec)
	assert.Equal(t, videoID.String(), body["videoId"])
	assert.Equal(t, "queued", body["state"])
	require.Len(t, h.jobs.enqueued, 1)
	assert.Equal(t, []string{"240p", "720p"}, h.jobs.enqueued[0].Profiles)
	assert.Equal(t, blob.Keys.Source(videoID.String()), h.jobs.enqueued[0].SourceKey)
	assert.Equal(t, 1, h.woken)

	// The same video again finds the job and wakes nobody.
	rec = h.do(t, "POST", "/transcode/jobs", "operator", `{"videoId":"`+videoID.String()+`"}`)
	require.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, body["id"], decode(t, rec)["id"])
	assert.Equal(t, 1, h.woken)

	// A restricted ladder and an explicit source.
	other := uuid.NewV7()
	h.source(t, "source/elsewhere")
	rec = h.do(
		t,
		"POST",
		"/transcode/jobs",
		"operator",
		`{"videoId":"`+other.String()+`","objectKey":"source/elsewhere","profiles":["720p"],"force":true}`,
	)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	last := h.jobs.enqueued[len(h.jobs.enqueued)-1]
	assert.Equal(t, []string{"720p"}, last.Profiles)
	assert.Equal(t, "source/elsewhere", last.SourceKey)
	assert.True(t, last.Force)

	// An unknown rung is a validation failure.
	rec = h.do(
		t,
		"POST",
		"/transcode/jobs",
		"operator",
		`{"videoId":"`+other.String()+`","profiles":["9000p"]}`,
	)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())

	// A missing videoId never reaches the handler.
	rec = h.do(t, "POST", "/transcode/jobs", "operator", `{}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
}

func TestCreateJobErrors(t *testing.T) {
	h := newHarness(t)
	videoID := uuid.NewV7()
	h.source(t, blob.Keys.Source(videoID.String()))

	h.jobs.enqueueErr = models.ErrVideoDeleted
	assert.Equal(t, http.StatusNotFound,
		h.do(t, "POST", "/transcode/jobs", "operator", `{"videoId":"`+videoID.String()+`"}`).Code)

	h.jobs.enqueueErr = errors.New("database down")
	assert.Equal(t, http.StatusInternalServerError,
		h.do(t, "POST", "/transcode/jobs", "operator", `{"videoId":"`+videoID.String()+`"}`).Code)

	h.jobs.enqueueErr, h.jobs.err = nil, errors.New("database down")
	assert.Equal(t, http.StatusInternalServerError,
		h.do(t, "POST", "/transcode/jobs", "operator", `{"videoId":"`+videoID.String()+`"}`).Code)
}

func TestGetAndCancelJob(t *testing.T) {
	h := newHarness(t)
	now := time.Now()
	job := &models.Job{
		ID:          uuid.NewV7(),
		VideoID:     uuid.NewV7(),
		State:       models.JobEncoding,
		Attempts:    1,
		Progress:    0.4,
		WorkerID:    "w/0",
		LeaseExpiry: &now,
		StartedAt:   &now,
		CreatedAt:   now,
		UpdatedAt:   now,
		Probe: &models.MediaProbe{
			DurationSeconds: 3,
			Width:           640,
			Height:          360,
			VideoCodec:      "h264",
			AudioCodec:      "aac",
		},
		Tasks: []models.Task{
			{
				ID:          uuid.NewV7(),
				Profile:     "240p",
				State:       models.TaskCompleted,
				Attempts:    1,
				CompletedAt: &now,
			},
			{ID: uuid.NewV7(), Profile: "360p", State: models.TaskFailed, Failure: "boom"},
		},
		Renditions: []models.Rendition{{
			ID: uuid.NewV7(), Profile: "240p", Width: 426, Height: 240,
			ObjectKey: "renditions/x/240p/manifest.m3u8", AudioCodec: "aac",
		}},
	}
	h.jobs.jobs[job.ID] = job

	rec := h.do(t, "GET", "/transcode/jobs/"+job.ID.String(), "operator", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := decode(t, rec)
	assert.Equal(t, "encoding", body["state"])
	assert.Equal(t, "w/0", body["workerId"])
	assert.InDelta(t, 640, body["probe"].(map[string]any)["width"], 0)
	tasks := body["tasks"].([]any)
	require.Len(t, tasks, 2)
	assert.Equal(t, "boom", tasks[1].(map[string]any)["failureReason"])
	assert.Equal(
		t,
		"renditions/x/240p/manifest.m3u8",
		body["renditions"].([]any)[0].(map[string]any)["objectKey"],
	)

	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(t, "GET", "/transcode/jobs/"+uuid.NewV7().String(), "operator", "").Code,
	)
	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(t, "GET", "/transcode/jobs/not-a-uuid", "operator", "").Code,
	)

	// The queue lists it as in flight.
	rec = h.do(t, "GET", "/transcode/queue", "operator", "")
	require.Equal(t, http.StatusOK, rec.Code)
	q := decode(t, rec)
	assert.InDelta(t, 2, q["depth"], 0)
	assert.InDelta(t, 1, q["inFlight"], 0)
	assert.InDelta(t, 1, q["workersBusy"], 0)
	assert.Len(t, q["jobs"], 1)

	rec = h.do(t, "POST", "/transcode/jobs/"+job.ID.String()+"/cancel", "operator", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "failed", decode(t, rec)["state"])
	assert.Equal(
		t,
		http.StatusConflict,
		h.do(t, "POST", "/transcode/jobs/"+job.ID.String()+"/cancel", "operator", "").Code,
	)
	assert.Equal(t, http.StatusNotFound,
		h.do(t, "POST", "/transcode/jobs/"+uuid.NewV7().String()+"/cancel", "operator", "").Code)

	h.jobs.err = errors.New("down")
	assert.Equal(
		t,
		http.StatusInternalServerError,
		h.do(t, "GET", "/transcode/queue", "operator", "").Code,
	)
}
