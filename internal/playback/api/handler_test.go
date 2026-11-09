package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	"github.com/franco-grobler/streamy-backend/internal/playback/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/cache/valkeytest"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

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

type videoPort struct {
	mu      sync.Mutex
	videos  map[string]*videocontract.Video
	visible map[string]bool
	err     error
	checks  int
}

func (v *videoPort) GetVideos(
	_ context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := map[string]*videocontract.Video{}
	for _, id := range req.GetVideoIds() {
		if x, ok := v.videos[id]; ok {
			out[id] = x
		}
	}

	return &videocontract.GetVideosResponse{Videos: out}, nil
}

func (v *videoPort) IsVisibleTo(
	_ context.Context,
	req *videocontract.IsVisibleToRequest,
) (*videocontract.IsVisibleToResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.checks++
	if v.err != nil {
		return nil, v.err
	}
	out := map[string]bool{}
	for _, id := range req.GetVideoIds() {
		out[id] = v.visible[id]
	}

	return &videocontract.IsVisibleToResponse{Visible: out}, nil
}

type transcodePort struct {
	sets map[string]*transcodecontract.GetRenditionsResponse
}

func (transcodePort) GetJobStatus(
	context.Context,
	*transcodecontract.GetJobStatusRequest,
) (*transcodecontract.GetJobStatusResponse, error) {
	return nil, errors.New("unused")
}

func (t transcodePort) GetRenditions(
	_ context.Context,
	req *transcodecontract.GetRenditionsRequest,
) (*transcodecontract.GetRenditionsResponse, error) {
	if s, ok := t.sets[req.GetVideoId()]; ok {
		return s, nil
	}

	return &transcodecontract.GetRenditionsResponse{}, nil
}

type positions struct {
	mu   sync.Mutex
	data map[[2]uuid.UUID]models.ResumePosition
}

func (p *positions) Write(
	_ context.Context,
	b models.Batch,
	_ int,
	_ time.Duration,
) ([]int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range b.Positions {
		p.data[[2]uuid.UUID{r.ViewerID, r.VideoID}] = r
	}

	return nil, nil
}

func (p *positions) Session(context.Context, uuid.UUID) (*models.SessionRecord, error) {
	return nil, models.ErrNotFound
}

func (p *positions) Position(
	_ context.Context,
	viewer, video uuid.UUID,
) (*models.ResumePosition, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if x, ok := p.data[[2]uuid.UUID{viewer, video}]; ok {
		return &x, nil
	}

	return nil, models.ErrNotFound
}

func (p *positions) SetPosition(
	ctx context.Context,
	r models.ResumePosition,
) (*models.ResumePosition, error) {
	p.mu.Lock()
	p.data[[2]uuid.UUID{r.ViewerID, r.VideoID}] = r
	p.mu.Unlock()

	return p.Position(ctx, r.ViewerID, r.VideoID)
}

func (p *positions) CloseSilent(context.Context, time.Time) (int64, error) { return 0, nil }

const (
	masterText = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=400000,RESOLUTION=426x240\n" +
		"240p/manifest.m3u8\n"
	variantText = "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4.0,\nseg_00000.m4s\n#EXTINF:2.0,\n" +
		"seg_00001.m4s\n#EXT-X-ENDLIST\n"
	mpdText = `<MPD><SegmentList><Initialization sourceURL="240p/init.mp4"/>` +
		`<SegmentURL media="240p/seg_00000.m4s"/></SegmentList></MPD>`
)

type harness struct {
	server    http.Handler
	video     *videoPort
	catalogue *services.Catalogue
	positions *positions
	recorder  *services.Recorder
	live      models.LiveSessions // Nil: in memory.
	viewer    uuid.UUID
	public    uuid.UUID // A public, encoded video.
	private   uuid.UUID
	pending   uuid.UUID // Published, still encoding.
	hidden    uuid.UUID // Exists, not watchable by this caller.
}

func newHarness(t testing.TB) *harness {
	t.Helper()

	return newHarnessWith(t, nil)
}

// newHarnessWith builds the harness on a given live session store.
func newHarnessWith(t testing.TB, live models.LiveSessions) *harness {
	t.Helper()

	store, err := blob.NewLocal(t.TempDir(), "http://blob.test", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	h := &harness{
		video: &videoPort{
			videos:  map[string]*videocontract.Video{},
			visible: map[string]bool{},
		},
		positions: &positions{data: map[[2]uuid.UUID]models.ResumePosition{}},
		live:      live,
		viewer:    uuid.NewV7(),
		public:    uuid.NewV7(),
		private:   uuid.NewV7(),
		pending:   uuid.NewV7(),
		hidden:    uuid.NewV7(),
	}
	add := func(id uuid.UUID, vis videocontract.Visibility, visible bool) {
		h.video.videos[id.String()] = &videocontract.Video{
			Id: id.String(), ChannelId: uuid.NewV7().String(),
			Title: "Clip", Visibility: vis, DurationSeconds: 6,
		}
		h.video.visible[id.String()] = visible
	}
	add(h.public, videocontract.Visibility_VISIBILITY_PUBLIC, true)
	add(h.private, videocontract.Visibility_VISIBILITY_PRIVATE, false)
	add(h.pending, videocontract.Visibility_VISIBILITY_PUBLIC, true)
	add(h.hidden, videocontract.Visibility_VISIBILITY_UNLISTED, false)

	vid := h.public.String()
	tc := transcodePort{sets: map[string]*transcodecontract.GetRenditionsResponse{vid: {
		JobId:           "job-1",
		HlsManifestKey:  blob.Keys.Master(vid),
		DashManifestKey: "renditions/" + vid + "/manifest.mpd",
		Renditions: []*transcodecontract.Rendition{
			{
				Profile:         "240p",
				Width:           426,
				Height:          240,
				BitrateBps:      400_000,
				VideoCodec:      "h264",
				AudioCodec:      "aac",
				ObjectKey:       blob.Keys.RenditionPrefix(vid, "240p") + "manifest.m3u8",
				DurationSeconds: 6,
			},
		},
	}}}
	ctx := context.Background()
	for key, body := range map[string]string{
		blob.Keys.Master(vid): masterText,
		blob.Keys.RenditionPrefix(vid, "240p") + "manifest.m3u8": variantText,
		"renditions/" + vid + "/manifest.mpd":                    mpdText,
		blob.Keys.Caption(vid, "en"):                             "WEBVTT",
	} {
		_, err := store.Put(ctx, key, strings.NewReader(body), blob.PutOptions{Size: -1})
		require.NoError(t, err)
	}

	config := playback.Config{PublicBaseURL: "http://api.test"}
	config.ApplyDefaults()
	metrics := services.NewMetrics()
	cat := services.NewCatalogue(config, h.video, tc, store, metrics, time.Now)
	h.catalogue = cat
	h.recorder = services.NewRecorder(config, h.positions, h.live, metrics, nil, time.Now)

	mux := http.NewServeMux()
	Mount(
		mux,
		NewService(config, cat, h.recorder, h.positions, store, metrics),
		tokens{"viewer": h.viewer}.authenticator(),
	)
	h.server = apierr.Middleware(apierr.Options{})(mux)

	return h
}

func (h *harness) do(t testing.TB, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.server.ServeHTTP(rec, req)

	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())

	return out
}

func TestGetPlayback(t *testing.T) {
	h := newHarness(t)
	vid := h.public.String()

	_, err := h.positions.SetPosition(context.Background(), models.ResumePosition{
		ViewerID: h.viewer, VideoID: h.public, Position: 3.5, UpdatedAt: time.Now(),
	})
	require.NoError(t, err)

	rec := h.do(t, "GET", "/playback/"+vid, "viewer", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Header().Get("Server-Timing"), "no live store, no live timing")
	body := decode(t, rec)
	assert.Equal(t, "Clip", body["title"])
	assert.InDelta(t, 6, body["durationSeconds"], 0)
	assert.Equal(t, "http://api.test/playback/"+vid+"/manifest.m3u8", body["hlsManifestUrl"])
	assert.Equal(t, "http://api.test/playback/"+vid+"/manifest.mpd", body["dashManifestUrl"])
	assert.NotEmpty(t, body["expiresAt"])
	renditions := body["renditions"].([]any)
	require.Len(t, renditions, 1)
	assert.Equal(t, "240p", renditions[0].(map[string]any)["profile"])
	captions := body["captions"].([]any)
	require.Len(t, captions, 1)
	assert.Contains(t, captions[0].(map[string]any)["url"], "signature=")
	assert.InDelta(t, 3.5, body["resumePosition"].(map[string]any)["positionSeconds"], 0)

	// Anonymous: no resume position.
	rec = h.do(t, "GET", "/playback/"+vid, "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, decode(t, rec), "resumePosition")
}

func TestRefusals(t *testing.T) {
	h := newHarness(t)

	for _, path := range []string{"", "/manifest.m3u8", "/manifest.mpd"} {
		assert.Equal(
			t,
			http.StatusNotFound,
			h.do(t, "GET", "/playback/"+h.private.String()+path, "", "").Code,
			"a private video is indistinguishable from a missing one: "+path,
		)
		assert.Equal(
			t,
			http.StatusNotFound,
			h.do(t, "GET", "/playback/"+uuid.NewV7().String()+path, "", "").Code,
		)
		assert.Equal(
			t,
			http.StatusForbidden,
			h.do(t, "GET", "/playback/"+h.hidden.String()+path, "", "").Code,
		)
		assert.Equal(
			t,
			http.StatusConflict,
			h.do(t, "GET", "/playback/"+h.pending.String()+path, "", "").Code,
		)
	}

	h.video.mu.Lock()
	h.video.videos[h.hidden.String()].AgeRestricted = true
	h.video.videos[h.hidden.String()].Status = videocontract.Status_STATUS_PUBLISHED
	h.video.mu.Unlock()
	h.catalogue.InvalidateVideo(h.hidden)
	for _, path := range []string{"", "/manifest.m3u8", "/manifest.mpd"} {
		res := h.do(t, "GET", "/playback/"+h.hidden.String()+path, "", "")
		assert.Equal(t, http.StatusForbidden, res.Code, path)
		assert.Contains(t, res.Body.String(), `"type":"age_restricted"`, path)
	}
	res := h.do(t, "POST", "/playback/sessions", "",
		`{"videoId":"`+h.hidden.String()+`","clientId":"c"}`)
	assert.Equal(t, http.StatusForbidden, res.Code)
	assert.Contains(t, res.Body.String(), `"type":"age_restricted"`)
	assert.Contains(t, res.Body.String(), "it is on, or whether it is on could not be checked")

	h.video.err = errors.New("video is down")
	for _, path := range []string{"", "/manifest.m3u8", "/manifest.mpd"} {
		assert.Equal(
			t,
			http.StatusServiceUnavailable,
			h.do(t, "GET", "/playback/"+h.public.String()+path, "", "").Code,
		)
	}
	assert.Equal(t, http.StatusServiceUnavailable, h.do(t, "POST", "/playback/sessions", "",
		`{"videoId":"`+h.public.String()+`","clientId":"c"}`).Code)
}

func TestHLSManifestsAreSignedAndCheckedEveryTime(t *testing.T) {
	h := newHarness(t)
	base := "/playback/" + h.public.String() + "/manifest.m3u8"

	rec := h.do(t, "GET", base, "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "application/vnd.apple.mpegurl", rec.Header().Get("Content-Type"))
	assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
	master := rec.Body.String()
	assert.Contains(t, master, "#EXT-X-STREAM-INF")
	assert.Contains(t, master, "\nmanifest.m3u8?rendition=240p\n")

	rec = h.do(t, "GET", base+"?rendition=240p", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var segments int
	for line := range strings.Lines(rec.Body.String()) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		segments++
		u, err := url.Parse(line)
		require.NoError(t, err)
		assert.Equal(t, "blob.test", u.Host)
		assert.NotEmpty(t, u.Query().Get("signature"), "every segment URL is signed")
		assert.NotEmpty(t, u.Query().Get("expires"))
	}
	assert.Equal(t, 2, segments)
	assert.Contains(t, rec.Body.String(), `#EXT-X-MAP:URI="http://blob.test/renditions/`)

	assert.Equal(t, http.StatusNotFound, h.do(t, "GET", base+"?rendition=4k", "", "").Code)

	// Made private after the manifest was served: the next request, for the
	// master or a variant, is refused although everything else is cached.
	checks := h.video.checks
	h.video.mu.Lock()
	h.video.visible[h.public.String()] = false
	h.video.mu.Unlock()
	assert.Equal(t, http.StatusForbidden, h.do(t, "GET", base, "", "").Code)
	assert.Equal(t, http.StatusForbidden, h.do(t, "GET", base+"?rendition=240p", "", "").Code)
	assert.Equal(t, checks+2, h.video.checks)
}

func TestDASHManifestIsSigned(t *testing.T) {
	h := newHarness(t)
	rec := h.do(t, "GET", "/playback/"+h.public.String()+"/manifest.mpd", "viewer", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "application/dash+xml", rec.Header().Get("Content-Type"))
	assert.Equal(t, 2, strings.Count(rec.Body.String(), "signature="))
	assert.NotContains(t, rec.Body.String(), `media="240p/`)
}

func TestResumePosition(t *testing.T) {
	h := newHarness(t)
	path := "/playback/" + h.public.String() + "/position"

	assert.Equal(t, http.StatusUnauthorized, h.do(t, "GET", path, "", "").Code)
	assert.Equal(t, http.StatusUnauthorized, h.do(t, "GET", path, "forged", "").Code)
	assert.Equal(t, http.StatusUnauthorized, h.do(t, "PUT", path, "", `{"positionSeconds":1}`).Code)
	assert.Equal(t, http.StatusNotFound, h.do(t, "GET", path, "viewer", "").Code)

	rec := h.do(t, "PUT", path, "viewer", `{"positionSeconds":12.5}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.InDelta(t, 12.5, decode(t, rec)["positionSeconds"], 0)

	rec = h.do(t, "GET", path, "viewer", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.InDelta(t, 12.5, decode(t, rec)["positionSeconds"], 0)

	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(t, "PUT", path, "viewer", `{"positionSeconds":-1}`).Code,
	)
}

func TestSessionLifecycle(t *testing.T) {
	h := newHarness(t)

	// Anonymous viewers must identify their client.
	rec := h.do(t, "POST", "/playback/sessions", "", `{"videoId":"`+h.public.String()+`"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(
			t,
			"POST",
			"/playback/sessions",
			"",
			`{"videoId":"`+h.private.String()+`","clientId":"c"}`,
		).Code,
	)

	rec = h.do(
		t,
		"POST",
		"/playback/sessions",
		"viewer",
		`{"videoId":"`+h.public.String()+`","device":"tv"}`,
	)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	session := decode(t, rec)
	assert.Equal(t, "tv", session["device"])
	assert.InDelta(t, 10, session["heartbeatIntervalSeconds"], 0)
	id := session["id"].(string)

	beat := "/playback/sessions/" + id + "/heartbeat"
	rec = h.do(t, "POST", beat, "viewer", `{"positionSeconds":4,"quality":"240p","playbackRate":1}`)
	assert.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Empty(t, rec.Body.String())
	assert.Regexp(t, `^live;dur=\d+\.\d{3};desc="memory 1 op"$`, rec.Header().Get("Server-Timing"),
		"a heartbeat reports its live store time apart")
	assert.Equal(
		t,
		http.StatusUnprocessableEntity,
		h.do(t, "POST", beat, "", `{"positionSeconds":-4}`).Code,
	)

	assert.Equal(
		t,
		http.StatusNoContent,
		h.do(t, "DELETE", "/playback/sessions/"+id, "viewer", "").Code,
	)
	p, err := h.positions.Position(context.Background(), h.viewer, h.public)
	require.NoError(t, err, "ending a session writes the resume position")
	assert.InDelta(t, 4, p.Position, 0)

	assert.Equal(t, http.StatusNotFound, h.do(t, "POST", beat, "", `{"positionSeconds":5}`).Code)
	assert.Equal(t, http.StatusNotFound, h.do(t, "DELETE", "/playback/sessions/"+id, "", "").Code)
	assert.Equal(
		t,
		http.StatusNotFound,
		h.do(
			t,
			"POST",
			"/playback/sessions/"+uuid.NewV7().String()+"/heartbeat",
			"",
			`{"positionSeconds":5}`,
		).Code,
	)
}

func openSession(b testing.TB, h *harness) string {
	b.Helper()
	rec := h.do(
		b,
		"POST",
		"/playback/sessions",
		"",
		`{"videoId":"`+h.public.String()+`","clientId":"bench"}`,
	)
	require.Equal(b, http.StatusCreated, rec.Code)
	var s map[string]any
	require.NoError(b, json.Unmarshal(rec.Body.Bytes(), &s))

	return s["id"].(string)
}

// benchStores are the live session stores the benchmarks compare; the
// Valkey one skips without STREAMY_TEST_VALKEY_ADDR.
var benchStores = []struct {
	name string
	live func(b *testing.B) models.LiveSessions
}{
	{playback.StoreMemory, func(*testing.B) models.LiveSessions { return nil }},
	{playback.StoreValkey, func(b *testing.B) models.LiveSessions {
		client := valkeytest.New(b, 0)
		config := playback.Config{}
		config.ApplyDefaults()

		return services.NewValkeySessions(client, valkeytest.Prefix(b, client),
			services.LiveOptionsFor(config))
	}},
}

// BenchmarkHeartbeatHTTP is the whole request: routing, authentication,
// decoding and validation by the generated server, then the recorder.
func BenchmarkHeartbeatHTTP(b *testing.B) {
	for _, store := range benchStores {
		b.Run(store.name, func(b *testing.B) {
			h := newHarnessWith(b, store.live(b))
			path := "/playback/sessions/" + openSession(b, h) + "/heartbeat"
			body := `{"positionSeconds":12.5,"playbackRate":1,"quality":"720p","buffering":false,"paused":false}`

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					req := httptest.NewRequest("POST", path, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					h.server.ServeHTTP(rec, req)
					if rec.Code != http.StatusAccepted {
						b.Fatalf("status %d", rec.Code)
					}
				}
			})
			b.StopTimer()
			_ = h.recorder.Flush(context.Background())
		})
	}
}

// BenchmarkHeartbeatRecorder is the module's own share: one atomic update of
// the session's live state (one Valkey script, or one map update in memory)
// and one append, across many concurrent sessions.
func BenchmarkHeartbeatRecorder(b *testing.B) {
	for _, store := range benchStores {
		b.Run(store.name, func(b *testing.B) {
			h := newHarnessWith(b, store.live(b))
			ids := make([]uuid.UUID, 64)
			for i := range ids {
				ids[i] = uuid.MustParse(openSession(b, h))
			}
			ctx := context.Background()

			var next sync.Mutex
			n := 0
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				next.Lock()
				id := ids[n%len(ids)]
				n++
				next.Unlock()
				pos := 0.0
				for pb.Next() {
					pos += 0.1
					if err := h.recorder.Heartbeat(
						ctx,
						id,
						services.Sample{Position: pos, Rate: 1, Quality: "720p"},
					); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.StopTimer()
			// The buffer is drained by the flush loop in a running module;
			// here it is discarded.
			_ = h.recorder.Flush(ctx)
		})
	}
}

// brokenLive is a live session store that cannot be reached.
type brokenLive struct{ models.LiveSessions }

func (brokenLive) Open(context.Context, models.LiveSession) error {
	return errors.New("valkey unreachable")
}

func TestCreateSessionFailsWhenTheLiveStoreDoes(t *testing.T) {
	h := newHarnessWith(t, brokenLive{})
	rec := h.do(t, "POST", "/playback/sessions", "",
		`{"videoId":"`+h.public.String()+`","clientId":"c"}`)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.Regexp(t, `^live;dur=\d+\.\d{3};desc="valkey 1 op"$`, rec.Header().Get("Server-Timing"),
		"a failed request still reports the time it waited")
}
