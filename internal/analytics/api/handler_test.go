package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/analytics/analyticstest"
	"github.com/franco-grobler/streamy-backend/internal/analytics/api"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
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
	*analyticstest.Env
	server *httptest.Server
	tokens tokens

	creator        string
	channel, video uuid.UUID
}

// period is the last two days, as the full dates the spec declares.
const period = "?from=2026-10-27&to=2026-10-28"

// newHarness builds a creator with a channel and a published video that
// has been watched, rated, commented on and subscribed to, rolled up.
func newHarness(t *testing.T) *harness {
	t.Helper()

	e := analyticstest.New(t)
	h := &harness{Env: e, tokens: tokens{}}
	h.server = httptest.NewServer(api.NewServer(api.NewService(e.Service), authn.New(h.tokens, "")))
	t.Cleanup(h.server.Close)

	owner := uuid.NewV7()
	h.creator = h.token(owner)
	h.channel = e.Users.Give(owner)
	h.video = e.Video.Add(h.channel, "The video", 100, analyticstest.Start)
	e.Publish(t, h.video, h.channel, 100)

	session := uuid.NewV7()
	e.Ingest(t, playbackcontract.SubjectSessionStarted, &playbackcontract.PlaybackSessionStarted{
		SessionId: session.String(), VideoId: h.video.String(), Country: "ZA",
		Device: playbackcontract.Device_DEVICE_WEB,
	})
	beats := &playbackcontract.PlaybackHeartbeatRecorded{}
	for i := range 5 {
		beats.Heartbeats = append(beats.Heartbeats, &playbackcontract.Heartbeat{
			SessionId:       session.String(),
			VideoId:         h.video.String(),
			PositionSeconds: float64(i * 10),
			RecordedAt: timestamppb.New(
				analyticstest.Start.Add(time.Duration(i) * 10 * time.Second),
			),
		})
	}
	e.Ingest(t, playbackcontract.SubjectHeartbeatRecorded, beats)
	e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
		SessionId: session.String(), VideoId: h.video.String(), ChannelId: h.channel.String(),
	})
	e.Ingest(
		t,
		engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{
			VideoId: h.video.String(), Current: engagementcontract.Rating_RATING_LIKE,
		},
	)
	e.Ingest(t, engagementcontract.SubjectSubscriptionCreated,
		&engagementcontract.EngagementSubscriptionCreated{ChannelId: h.channel.String()})
	_, _, err := e.Service.RecordBeacons(t.Context(), nil, "seed", []models.Beacon{{
		Kind: models.KindImpression, OccurredAt: analyticstest.Start, VideoID: &h.video,
		Surface: "feed",
	}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return e.Count(
			t,
			`select count(*) from analytics.raw_events where kind = 'impression'`,
		) == 1
	}, 5*time.Second, 10*time.Millisecond)
	e.RollAll(t)

	return h
}

func (h *harness) token(user uuid.UUID) string {
	token := "token-" + user.String()
	h.tokens[token] = user

	return token
}

type response struct {
	status int
	body   map[string]any
}

func (h *harness) do(t *testing.T, method, path, token string, body any) response {
	t.Helper()

	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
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
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	if len(raw) > 0 && raw[0] == '{' {
		require.NoError(t, json.Unmarshal(raw, &out.body))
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

func (h *harness) routes() []string {
	c, v := h.channel.String(), h.video.String()
	return []string{
		"/analytics/channels/" + c + "/overview" + period,
		"/analytics/channels/" + c + "/videos" + period,
		"/analytics/channels/" + c + "/subscribers" + period,
		"/analytics/channels/" + c + "/realtime",
		"/analytics/videos/" + v + "/overview" + period,
		"/analytics/videos/" + v + "/retention" + period,
		"/analytics/videos/" + v + "/traffic-sources" + period,
		"/analytics/videos/" + v + "/demographics" + period,
		"/analytics/videos/" + v + "/engagement" + period,
	}
}

// Every report is the owner's alone.
func TestReportsAreOwnerOnly(t *testing.T) {
	h := newHarness(t)
	stranger := uuid.NewV7()
	h.Users.Give(stranger)
	strangerToken := h.token(stranger)

	for _, path := range h.routes() {
		assert.Equal(
			t,
			http.StatusUnauthorized,
			h.do(t, http.MethodGet, path, "", nil).status,
			path,
		)
		assert.Equal(t, http.StatusForbidden,
			h.do(t, http.MethodGet, path, strangerToken, nil).status, path)
		assert.Equal(t, http.StatusOK, h.do(t, http.MethodGet, path, h.creator, nil).status, path)
	}

	unknown := uuid.NewV7().String()
	for _, path := range []string{
		"/analytics/channels/" + unknown + "/overview" + period,
		"/analytics/channels/" + unknown + "/realtime",
		"/analytics/videos/" + unknown + "/overview" + period,
	} {
		assert.Equal(t, http.StatusNotFound, h.do(t, http.MethodGet, path, h.creator, nil).status,
			path)
	}

	h.Users.SetErr(analyticstest.Unavailable)
	for _, path := range h.routes() {
		assert.Equal(t, http.StatusServiceUnavailable,
			h.do(t, http.MethodGet, path, h.creator, nil).status, path)
	}
}

func TestChannelReports(t *testing.T) {
	h := newHarness(t)
	c := "/analytics/channels/" + h.channel.String()

	res := h.do(t, http.MethodGet, c+"/overview"+period, h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, h.channel.String(), res.body["channelId"])
	p := obj(t, res.body["period"])
	assert.Equal(t, "day", p["granularity"])
	assert.Equal(t, false, p["approximate"])
	totals := obj(t, res.body["totals"])
	assert.Equal(t, 1.0, totals["views"])
	assert.Equal(t, 40.0, totals["watchTimeSeconds"])
	assert.Equal(t, 40.0, totals["averageViewDurationSeconds"])
	assert.Equal(t, 1.0, totals["likes"])
	assert.Equal(t, 1.0, totals["impressions"])
	assert.Equal(t, 1.0, totals["clickThroughRate"])
	assert.Equal(t, 1.0, totals["engagementRate"])
	assert.Equal(t, 1.0, totals["subscribersGained"])
	assert.Len(t, list(t, res.body["series"]), 1)

	res = h.do(
		t,
		http.MethodGet,
		c+"/overview?from=2026-10-28&to=2026-10-28&granularity=hour",
		h.creator,
		nil,
	)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "hour", obj(t, res.body["period"])["granularity"])

	res = h.do(t, http.MethodGet, c+"/videos"+period+"&sort=watch-time&limit=1", h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	items := list(t, res.body["items"])
	require.Len(t, items, 1)
	item := obj(t, items[0])
	assert.Equal(t, h.video.String(), item["videoId"])
	assert.Equal(t, "The video", item["title"])
	assert.Equal(t, 100.0, item["durationSeconds"])
	assert.Equal(t, 40.0, obj(t, item["totals"])["averagePercentageViewed"])

	// A second video makes a second page.
	other := h.Video.Add(h.channel, "Other", 0, analyticstest.Start)
	h.Publish(t, other, h.channel, 0)
	res = h.do(t, http.MethodGet, c+"/videos"+period+"&limit=1", h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	cursor, ok := res.body["nextCursor"].(string)
	require.True(t, ok)
	res = h.do(t, http.MethodGet, c+"/videos"+period+"&limit=1&cursor="+cursor, h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, other.String(), obj(t, list(t, res.body["items"])[0])["videoId"])
	assert.NotContains(t, res.body, "nextCursor")

	res = h.do(t, http.MethodGet, c+"/subscribers"+period, h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, 1.0, res.body["gained"])
	assert.Equal(t, 0.0, res.body["lost"])
	assert.Equal(t, 1.0, res.body["net"])
	assert.Equal(t, 1.0, res.body["total"])

	res = h.do(t, http.MethodGet, c+"/realtime", h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, true, res.body["approximate"])
	assert.Equal(t, 48.0, res.body["windowHours"])
	assert.Equal(t, 1.0, res.body["views"])
	assert.Equal(t, 50.0, res.body["watchTimeSeconds"])
	top := list(t, res.body["topVideos"])
	require.Len(t, top, 1)
	assert.Equal(t, "The video", obj(t, top[0])["title"])
}

func TestVideoReports(t *testing.T) {
	h := newHarness(t)
	v := "/analytics/videos/" + h.video.String()

	res := h.do(t, http.MethodGet, v+"/overview"+period, h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "The video", res.body["title"])
	assert.Equal(t, 100.0, res.body["durationSeconds"])
	assert.NotEmpty(t, res.body["publishedAt"])
	assert.Equal(t, 40.0, obj(t, res.body["totals"])["averagePercentageViewed"])

	res = h.do(t, http.MethodGet, v+"/retention"+period, h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	buckets := list(t, res.body["buckets"])
	require.Len(t, buckets, 10)
	first, fifth := obj(t, buckets[0]), obj(t, buckets[5])
	assert.Equal(t, 1.0, first["share"])
	assert.Equal(t, 0.0, fifth["share"])
	assert.Equal(t, 50.0, fifth["positionSeconds"])

	res = h.do(t, http.MethodGet, v+"/traffic-sources"+period, h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	sources := list(t, res.body["items"])
	require.Len(t, sources, 1)
	assert.Equal(t, "external", obj(t, sources[0])["source"])

	res = h.do(t, http.MethodGet, v+"/demographics"+period, h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	geo := list(t, res.body["geography"])
	require.Len(t, geo, 1)
	assert.Equal(t, "ZA", obj(t, geo[0])["value"])
	assert.Equal(t, 1.0, obj(t, geo[0])["share"])
	assert.NotContains(t, res.body, "language", "no event carries a viewer's language")

	res = h.do(t, http.MethodGet, v+"/engagement"+period, h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, 1.0, obj(t, res.body["totals"])["likes"])

	// A video with no duration has no curve.
	silent := h.Video.Add(h.channel, "Silent", 0, analyticstest.Start)
	res = h.do(t, http.MethodGet, "/analytics/videos/"+silent.String()+"/retention"+period,
		h.creator, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Empty(t, list(t, res.body["buckets"]))
}

func TestReportValidation(t *testing.T) {
	h := newHarness(t)
	c := "/analytics/channels/" + h.channel.String()

	for _, path := range []string{
		c + "/overview",
		c + "/overview?from=2026-10-28",
		c + "/overview?from=yesterday&to=2026-10-28",
		// A timestamp is not a date: format: date takes YYYY-MM-DD only.
		c + "/overview?from=2026-10-27T00:00:00Z&to=2026-10-28",
		c + "/overview?from=2026-10-28&to=2026-10-01",
		c + "/overview?from=2020-01-01&to=2026-10-28",
		c + "/overview" + period + "&granularity=minute",
		c + "/videos" + period + "&sort=random",
		c + "/videos" + period + "&limit=0",
		c + "/videos" + period + "&cursor=bogus",
		"/analytics/videos/" + h.video.String() +
			"/overview?from=2026-10-28&to=2026-10-01",
		"/analytics/channels/not-a-uuid/overview" + period,
	} {
		res := h.do(t, http.MethodGet, path, h.creator, nil)
		assert.Equal(t, http.StatusUnprocessableEntity, res.status, path)
	}
}

func TestRecordBeacons(t *testing.T) {
	h := newHarness(t)
	video := h.video.String()
	now := analyticstest.Start.Format(time.RFC3339)

	res := h.do(t, http.MethodPost, "/analytics/events", "", map[string]any{
		"events": []map[string]any{
			{
				"kind": "impression", "occurredAt": now, "videoId": video, "surface": "feed",
				"clientId": "anon",
			},
			{"kind": "share", "occurredAt": now},
		},
	})
	require.Equal(t, http.StatusAccepted, res.status)
	assert.Equal(t, 1.0, res.body["accepted"])
	assert.Equal(t, 1.0, res.body["rejected"])

	res = h.do(t, http.MethodPost, "/analytics/events", h.creator, map[string]any{
		"events": []map[string]any{
			{"kind": "thumbnail-click", "occurredAt": now, "videoId": video},
		},
	})
	require.Equal(t, http.StatusAccepted, res.status)

	for _, body := range []any{
		map[string]any{"events": []map[string]any{}},
		map[string]any{"events": []map[string]any{{"kind": "view", "occurredAt": now}}},
		map[string]any{"events": []map[string]any{{"kind": "share"}}},
	} {
		assert.Equal(t, http.StatusUnprocessableEntity,
			h.do(t, http.MethodPost, "/analytics/events", "", body).status, body)
	}

	// Past the per-client limit, the client is told to slow down.
	batch := make([]map[string]any, 100)
	for i := range batch {
		batch[i] = map[string]any{
			"kind": "impression", "occurredAt": now, "videoId": video,
			"clientId": "noisy",
		}
	}
	limited := false
	for range 10 {
		res = h.do(t, http.MethodPost, "/analytics/events", "", map[string]any{"events": batch})
		if res.status == http.StatusTooManyRequests {
			limited = true
			break
		}
		require.Equal(t, http.StatusAccepted, res.status)
	}
	assert.True(t, limited)
}

// Called without the generated server's authentication, every report
// refuses an anonymous caller.
func TestHandlerRequiresACaller(t *testing.T) {
	s := api.NewService(nil)
	ctx := t.Context()

	errs := []error{}
	collect := func(_ any, err error) { errs = append(errs, err) }
	collect(s.GetChannelOverview(ctx, api.GetChannelOverviewRequest{}))
	collect(s.GetChannelVideos(ctx, api.GetChannelVideosRequest{}))
	collect(s.GetChannelSubscribers(ctx, api.GetChannelSubscribersRequest{}))
	collect(s.GetChannelRealtime(ctx, api.GetChannelRealtimeRequest{}))
	collect(s.GetVideoOverview(ctx, api.GetVideoOverviewRequest{}))
	collect(s.GetVideoRetention(ctx, api.GetVideoRetentionRequest{}))
	collect(s.GetVideoTrafficSources(ctx, api.GetVideoTrafficSourcesRequest{}))
	collect(s.GetVideoDemographics(ctx, api.GetVideoDemographicsRequest{}))
	collect(s.GetVideoEngagement(ctx, api.GetVideoEngagementRequest{}))

	for i, err := range errs {
		var p *apierr.Problem
		require.ErrorAs(t, err, &p, i)
		assert.Equal(t, http.StatusUnauthorized, p.StatusCode(), i)
	}
}

// A failure the handler does not recognise is a 500 with its detail
// withheld.
func TestUnexpectedFailuresAre500s(t *testing.T) {
	h := newHarness(t)
	h.Exec(t, `drop table analytics.video_daily cascade`)
	h.Exec(t, `drop table analytics.channel_daily cascade`)
	h.Exec(t, `drop table analytics.realtime_views cascade`)
	h.Exec(t, `drop table analytics.traffic_daily cascade`)
	h.Exec(t, `drop table analytics.demographic_daily cascade`)

	for _, path := range h.routes() {
		assert.Equal(t, http.StatusInternalServerError,
			h.do(t, http.MethodGet, path, h.creator, nil).status, path)
	}

	h.Exec(t, `drop table analytics.rollup_windows cascade`)
	assert.Equal(t, http.StatusInternalServerError,
		h.do(t, http.MethodGet, h.routes()[0], h.creator, nil).status)
}
