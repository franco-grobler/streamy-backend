package api_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/engagement/api"
	"github.com/franco-grobler/streamy-backend/internal/engagement/engagementtest"
	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
	"github.com/franco-grobler/streamy-backend/internal/engagement/services"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

type env struct {
	db     *pgtest.DB
	store  *services.Store
	video  *engagementtest.Video
	users  *engagementtest.Users
	server http.Handler
}

func newEnv(t *testing.T, opts api.Options) *env {
	t.Helper()

	db := engagementtest.NewDB(t)
	ob, err := outbox.New("engagement")
	require.NoError(t, err)
	store := services.NewStore(db.DB, ob)
	video := engagementtest.NewVideo()
	users := engagementtest.NewUsers()

	return &env{
		db: db, store: store, video: video, users: users,
		server: api.NewServer(api.NewService(store, store, store, video, users, opts),
			engagementtest.Authenticator{}),
	}
}

func (e *env) do(t *testing.T, method, path string, body any, token string) (int, map[string]any) {
	t.Helper()

	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		require.NoError(t, err)
	}

	req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	e.server.ServeHTTP(rec, req)

	var out map[string]any
	if rec.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	}

	return rec.Code, out
}

func (e *env) view(t *testing.T, viewer, video uuid.UUID, at time.Time) {
	t.Helper()
	require.NoError(t, pg.InTx(t.Context(), e.db.DB, func(tx *sql.Tx) error {
		return e.store.RecordView(t.Context(), tx, models.View{
			VideoID: video, ViewerID: &viewer, RecordHistory: true, OccurredAt: at,
		})
	}))
}

func TestRatingAVideo(t *testing.T) {
	e := newEnv(t, api.Options{})
	viewer := uuid.NewV7().String()
	video := e.video.Add(uuid.NewV7()).String()

	code, body := e.do(
		t,
		http.MethodPut,
		"/videos/"+video+"/rating",
		map[string]any{"rating": "like"},
		viewer,
	)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, video, body["videoId"])
	assert.EqualValues(t, 1, body["likes"])
	assert.Equal(t, "like", body["viewerRating"])

	code, body = e.do(
		t,
		http.MethodPut,
		"/videos/"+video+"/rating",
		map[string]any{"rating": "dislike"},
		viewer,
	)
	require.Equal(t, http.StatusOK, code, body)
	assert.EqualValues(t, 0, body["likes"])
	assert.EqualValues(t, 1, body["dislikes"])

	// Anonymous stats have no viewer rating; the viewer's own do.
	code, body = e.do(t, http.MethodGet, "/videos/"+video+"/stats", nil, "")
	require.Equal(t, http.StatusOK, code, body)
	assert.NotContains(t, body, "viewerRating")
	assert.EqualValues(t, 1, body["dislikes"])

	code, body = e.do(t, http.MethodGet, "/videos/"+video+"/stats", nil, viewer)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "dislike", body["viewerRating"])

	code, body = e.do(t, http.MethodDelete, "/videos/"+video+"/rating", nil, viewer)
	require.Equal(t, http.StatusOK, code, body)
	assert.EqualValues(t, 0, body["dislikes"])
	assert.NotContains(t, body, "viewerRating")
}

func TestRatingIsRefusedForWhatTheViewerCannotWatch(t *testing.T) {
	e := newEnv(t, api.Options{})
	owner, viewer := uuid.NewV7(), uuid.NewV7().String()
	private := e.video.AddWith(uuid.NewV7(), owner, videocontract.Visibility_VISIBILITY_PRIVATE).
		String()

	code, _ := e.do(
		t,
		http.MethodPut,
		"/videos/"+private+"/rating",
		map[string]any{"rating": "like"},
		viewer,
	)
	assert.Equal(t, http.StatusNotFound, code, "a private video is not rateable by others")

	code, _ = e.do(
		t,
		http.MethodPut,
		"/videos/"+private+"/rating",
		map[string]any{"rating": "like"},
		owner.String(),
	)
	assert.Equal(t, http.StatusOK, code, "its owner can")

	missing := uuid.NewV7().String()
	code, _ = e.do(
		t,
		http.MethodPut,
		"/videos/"+missing+"/rating",
		map[string]any{"rating": "like"},
		viewer,
	)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodDelete, "/videos/"+missing+"/rating", nil, viewer)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodGet, "/videos/"+missing+"/stats", nil, "")
	assert.Equal(t, http.StatusNotFound, code)

	// The owner may still remove a rating from a video they can no longer
	// see; existence is all that is checked.
	code, _ = e.do(t, http.MethodDelete, "/videos/"+private+"/rating", nil, viewer)
	assert.Equal(t, http.StatusOK, code)
}

func TestRatingValidationAndAuthentication(t *testing.T) {
	e := newEnv(t, api.Options{})
	video := e.video.Add(uuid.NewV7()).String()
	viewer := uuid.NewV7().String()

	code, _ := e.do(
		t,
		http.MethodPut,
		"/videos/"+video+"/rating",
		map[string]any{"rating": "like"},
		"",
	)
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = e.do(
		t,
		http.MethodPut,
		"/videos/"+video+"/rating",
		map[string]any{"rating": "love"},
		viewer,
	)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
	code, _ = e.do(
		t,
		http.MethodPut,
		"/videos/not-a-uuid/rating",
		map[string]any{"rating": "like"},
		viewer,
	)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
}

// When video cannot be reached, a write that needs its answer fails with a
// 503 rather than guessing, and a read degrades to serving engagement's own
// data unchecked.
func TestVideoOutagesDegradeReadsAndRefuseWrites(t *testing.T) {
	e := newEnv(t, api.Options{})
	viewer := uuid.NewV7()
	video := e.video.Add(uuid.NewV7())
	_, err := e.store.SetRating(t.Context(), viewer, video, models.RatingLike)
	require.NoError(t, err)
	e.view(t, viewer, video, time.Now())

	e.video.SetErrs(engagementtest.Unavailable, engagementtest.Unavailable)

	code, _ := e.do(t, http.MethodPut, "/videos/"+video.String()+"/rating",
		map[string]any{"rating": "dislike"}, viewer.String())
	assert.Equal(t, http.StatusServiceUnavailable, code)
	code, _ = e.do(t, http.MethodDelete, "/videos/"+video.String()+"/rating", nil, viewer.String())
	assert.Equal(t, http.StatusServiceUnavailable, code)

	code, body := e.do(t, http.MethodGet, "/videos/"+video.String()+"/stats", nil, viewer.String())
	require.Equal(t, http.StatusOK, code, body)
	assert.EqualValues(t, 1, body["likes"])
	assert.EqualValues(t, 1, body["views"])

	code, body = e.do(t, http.MethodGet, "/users/me/history", nil, viewer.String())
	require.Equal(t, http.StatusOK, code, body)
	assert.Len(t, body["items"], 1, "history is served unhydrated")
}

func TestSubscriptions(t *testing.T) {
	e := newEnv(t, api.Options{})
	viewer := uuid.NewV7().String()
	channels := []string{
		e.users.Add("a").String(), e.users.Add("b").String(), e.users.Add("c").String(),
	}

	for _, c := range channels {
		code, body := e.do(t, http.MethodPut, "/channels/"+c+"/subscription", nil, viewer)
		require.Equal(t, http.StatusOK, code, body)
		assert.Equal(t, c, body["channelId"])
		assert.NotEmpty(t, body["id"])
		assert.NotEmpty(t, body["subscribedAt"])
	}
	code, again := e.do(t, http.MethodPut, "/channels/"+channels[0]+"/subscription", nil, viewer)
	require.Equal(t, http.StatusOK, code)

	code, page := e.do(t, http.MethodGet, "/users/me/subscriptions?limit=2", nil, viewer)
	require.Equal(t, http.StatusOK, code, page)
	require.Len(t, page["items"], 2)
	assert.Equal(t, channels[2], page["items"].([]any)[0].(map[string]any)["channelId"])
	code, rest := e.do(
		t,
		http.MethodGet,
		"/users/me/subscriptions?cursor="+page["nextCursor"].(string),
		nil,
		viewer,
	)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, rest["items"], 1)
	assert.Equal(t, again["id"], rest["items"].([]any)[0].(map[string]any)["id"])
	assert.NotContains(t, rest, "nextCursor")

	code, _ = e.do(t, http.MethodGet, "/users/me/subscriptions?cursor=junk!", nil, viewer)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)

	code, counted := e.do(t, http.MethodGet, "/channels/"+channels[0]+"/subscribers", nil, "")
	require.Equal(t, http.StatusOK, code)
	assert.EqualValues(t, 1, counted["count"])
	assert.Equal(t, false, counted["public"])
	assert.NotContains(t, counted, "items", "the list is private by default")

	code, _ = e.do(t, http.MethodDelete, "/channels/"+channels[0]+"/subscription", nil, viewer)
	assert.Equal(t, http.StatusNoContent, code)
	code, _ = e.do(t, http.MethodDelete, "/channels/"+channels[0]+"/subscription", nil, viewer)
	assert.Equal(t, http.StatusNoContent, code, "unsubscribing twice is fine")

	code, counted = e.do(t, http.MethodGet, "/channels/"+channels[0]+"/subscribers", nil, "")
	require.Equal(t, http.StatusOK, code)
	assert.EqualValues(t, 0, counted["count"])

	code, _ = e.do(t, http.MethodPut, "/channels/"+channels[0]+"/subscription", nil, "")
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = e.do(t, http.MethodGet, "/users/me/subscriptions", nil, "")
	assert.Equal(t, http.StatusUnauthorized, code)
}

// A page of subscriptions carries each channel, from one GetChannels call: a
// channel users no longer has is left out, and the page degrades to bare
// subscriptions when users cannot be reached.
func TestSubscriptionsCarryTheirChannels(t *testing.T) {
	e := newEnv(t, api.Options{})
	viewer := uuid.NewV7().String()
	pictured := e.users.Add("pictured")
	plain := uuid.NewV7()
	e.users.Put(&userscontract.Channel{Id: plain.String(), Title: "Plain", Handle: "@plain"})
	gone := e.users.Add("gone")
	for _, c := range []uuid.UUID{pictured, plain, gone} {
		code, body := e.do(t, http.MethodPut, "/channels/"+c.String()+"/subscription", nil, viewer)
		require.Equal(t, http.StatusOK, code, body)
	}
	e.users.Remove(gone)

	code, page := e.do(t, http.MethodGet, "/users/me/subscriptions", nil, viewer)
	require.Equal(t, http.StatusOK, code, page)
	items := page["items"].([]any)
	require.Len(t, items, 2, "the channel that is gone is left out")
	newest, oldest := items[0].(map[string]any), items[1].(map[string]any)
	assert.Equal(t, plain.String(), newest["channelId"])
	assert.NotEmpty(t, newest["id"])
	assert.NotEmpty(t, newest["subscribedAt"])
	assert.Equal(t, map[string]any{"title": "Plain", "handle": "@plain"}, newest["channel"],
		"no avatar, so none is sent")
	assert.Equal(t, pictured.String(), oldest["channelId"])
	assert.Equal(t, map[string]any{
		"title":     "pictured",
		"handle":    "@pictured",
		"avatarUrl": "https://img.example/pictured.png",
	}, oldest["channel"])

	calls, asked := e.users.Calls()
	assert.Equal(t, 1, calls, "one GetChannels for the page")
	assert.ElementsMatch(t, []string{pictured.String(), plain.String(), gone.String()}, asked)

	// A first page of one is the channel that is gone, left out; the cursor
	// still carries on past it.
	code, page = e.do(t, http.MethodGet, "/users/me/subscriptions?limit=1", nil, viewer)
	require.Equal(t, http.StatusOK, code, page)
	assert.Empty(t, page["items"])
	code, page = e.do(t, http.MethodGet,
		"/users/me/subscriptions?limit=1&cursor="+page["nextCursor"].(string), nil, viewer)
	require.Equal(t, http.StatusOK, code, page)
	require.Len(t, page["items"], 1)
	assert.Equal(t, plain.String(), page["items"].([]any)[0].(map[string]any)["channelId"])

	e.users.SetErr(engagementtest.Unavailable)
	code, page = e.do(t, http.MethodGet, "/users/me/subscriptions", nil, viewer)
	require.Equal(t, http.StatusOK, code, page)
	items = page["items"].([]any)
	require.Len(t, items, 3, "served without channels, none left out")
	for _, it := range items {
		assert.NotContains(t, it, "channel")
	}
	e.users.SetErr(nil)

	// Subscribing does not look the channel up, so a subscription to one that
	// never existed is left out as well, and nothing cleans it up: the single
	// read still answers it, and only DELETE takes it away.
	never := uuid.NewV7().String()
	code, _ = e.do(t, http.MethodPut, "/channels/"+never+"/subscription", nil, viewer)
	require.Equal(t, http.StatusOK, code)
	code, page = e.do(t, http.MethodGet, "/users/me/subscriptions", nil, viewer)
	require.Equal(t, http.StatusOK, code, page)
	require.Len(t, page["items"], 2, "left out of the list")
	for _, it := range page["items"].([]any) {
		assert.NotEqual(t, never, it.(map[string]any)["channelId"])
	}
	code, _ = e.do(t, http.MethodGet, "/channels/"+never+"/subscription", nil, viewer)
	assert.Equal(t, http.StatusOK, code, "the single read still answers it")
	code, _ = e.do(t, http.MethodDelete, "/channels/"+never+"/subscription", nil, viewer)
	require.Equal(t, http.StatusNoContent, code)
	code, _ = e.do(t, http.MethodGet, "/channels/"+never+"/subscription", nil, viewer)
	assert.Equal(t, http.StatusNotFound, code, "DELETE takes it away")

	// An empty page asks nobody.
	before, _ := e.users.Calls()
	code, page = e.do(t, http.MethodGet, "/users/me/subscriptions", nil, uuid.NewV7().String())
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, page["items"])
	after, _ := e.users.Calls()
	assert.Equal(t, before, after)
}

// A subscribe button asks about its one channel: the subscription when there
// is one, and a 404 naming the subscription as the missing resource when
// there is not.
func TestGetSubscription(t *testing.T) {
	e := newEnv(t, api.Options{})
	viewer, other := uuid.NewV7().String(), uuid.NewV7().String()
	channel := uuid.NewV7().String()
	path := "/channels/" + channel + "/subscription"

	code, body := e.do(t, http.MethodGet, path, nil, viewer)
	require.Equal(t, http.StatusNotFound, code, body)
	assert.Equal(t, "subscription", body["resource"])
	assert.Equal(t, "the caller does not subscribe to this channel", body["detail"])

	code, created := e.do(t, http.MethodPut, path, nil, viewer)
	require.Equal(t, http.StatusOK, code, created)

	code, body = e.do(t, http.MethodGet, path, nil, viewer)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, created, body, "the subscription, as subscribing returned it")

	code, body = e.do(t, http.MethodGet, path, nil, other)
	assert.Equal(t, http.StatusNotFound, code, "another viewer does not subscribe")
	assert.Equal(t, "subscription", body["resource"])

	code, _ = e.do(t, http.MethodDelete, path, nil, viewer)
	require.Equal(t, http.StatusNoContent, code)
	code, _ = e.do(t, http.MethodGet, path, nil, viewer)
	assert.Equal(t, http.StatusNotFound, code, "not once unsubscribed")

	code, _ = e.do(t, http.MethodGet, path, nil, "")
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = e.do(t, http.MethodGet, "/channels/not-a-uuid/subscription", nil, viewer)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
}

func TestPublicSubscriberLists(t *testing.T) {
	e := newEnv(t, api.Options{PublicSubscriberLists: true})
	channel := uuid.NewV7().String()
	for range 3 {
		code, _ := e.do(
			t,
			http.MethodPut,
			"/channels/"+channel+"/subscription",
			nil,
			uuid.NewV7().String(),
		)
		require.Equal(t, http.StatusOK, code)
	}

	code, page := e.do(t, http.MethodGet, "/channels/"+channel+"/subscribers?limit=2", nil, "")
	require.Equal(t, http.StatusOK, code, page)
	assert.Equal(t, true, page["public"])
	assert.EqualValues(t, 3, page["count"])
	require.Len(t, page["items"], 2)

	code, rest := e.do(t, http.MethodGet,
		"/channels/"+channel+"/subscribers?cursor="+page["nextCursor"].(string), nil, "")
	require.Equal(t, http.StatusOK, code)
	assert.Len(t, rest["items"], 1)

	code, _ = e.do(t, http.MethodGet, "/channels/"+channel+"/subscribers?cursor=%25", nil, "")
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
	code, _ = e.do(t, http.MethodGet, "/channels/"+channel+"/subscribers?limit=5000", nil, "")
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
}

func TestHistoryEndpoints(t *testing.T) {
	e := newEnv(t, api.Options{})
	viewer := uuid.NewV7()
	token := viewer.String()
	kept, deleted, removed := e.video.Add(
		uuid.NewV7(),
	), e.video.Add(
		uuid.NewV7(),
	), e.video.Add(
		uuid.NewV7(),
	)
	now := time.Now()
	e.view(t, viewer, kept, now.Add(-3*time.Minute))
	e.view(t, viewer, deleted, now.Add(-2*time.Minute))
	e.view(t, viewer, removed, now.Add(-time.Minute))

	// A video deleted whose video.deleted has not arrived yet is dropped by
	// the hydration.
	e.video.Remove(deleted)

	code, page := e.do(t, http.MethodGet, "/users/me/history", nil, token)
	require.Equal(t, http.StatusOK, code, page)
	items := page["items"].([]any)
	require.Len(t, items, 2)
	assert.Equal(t, removed.String(), items[0].(map[string]any)["videoId"])
	assert.Equal(t, kept.String(), items[1].(map[string]any)["videoId"])

	code, _ = e.do(t, http.MethodDelete, "/users/me/history/"+removed.String(), nil, token)
	assert.Equal(t, http.StatusNoContent, code)
	// The first page of one is the deleted video, hydrated away; the cursor
	// still carries on past it.
	code, page = e.do(t, http.MethodGet, "/users/me/history?limit=1", nil, token)
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, page["items"])
	code, page = e.do(
		t,
		http.MethodGet,
		"/users/me/history?limit=1&cursor="+page["nextCursor"].(string),
		nil,
		token,
	)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, page["items"], 1)
	assert.Equal(t, kept.String(), page["items"].([]any)[0].(map[string]any)["videoId"])

	code, _ = e.do(t, http.MethodGet, "/users/me/history?cursor=bad!", nil, token)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)

	code, settings := e.do(t, http.MethodGet, "/users/me/history/pause", nil, token)
	require.Equal(t, http.StatusOK, code, settings)
	assert.Equal(t, map[string]any{"paused": false}, settings, "recorded until paused")

	code, settings = e.do(
		t,
		http.MethodPut,
		"/users/me/history/pause",
		map[string]any{"paused": true},
		token,
	)
	require.Equal(t, http.StatusOK, code, settings)
	assert.Equal(t, true, settings["paused"])
	code, _ = e.do(t, http.MethodPut, "/users/me/history/pause", map[string]any{}, token)
	assert.GreaterOrEqual(t, code, 400, "paused is required")

	code, settings = e.do(t, http.MethodGet, "/users/me/history/pause", nil, token)
	require.Equal(t, http.StatusOK, code, settings)
	assert.Equal(t, map[string]any{"paused": true}, settings, "the stored setting")
	code, settings = e.do(t, http.MethodGet, "/users/me/history/pause", nil, uuid.NewV7().String())
	require.Equal(t, http.StatusOK, code, settings)
	assert.Equal(t, false, settings["paused"], "one viewer's setting is not another's")

	code, _ = e.do(t, http.MethodPut, "/users/me/history/pause",
		map[string]any{"paused": false}, token)
	require.Equal(t, http.StatusOK, code)
	code, settings = e.do(t, http.MethodGet, "/users/me/history/pause", nil, token)
	require.Equal(t, http.StatusOK, code, settings)
	assert.Equal(t, false, settings["paused"], "resumed")

	code, _ = e.do(t, http.MethodDelete, "/users/me/history", nil, token)
	assert.Equal(t, http.StatusNoContent, code)
	code, page = e.do(t, http.MethodGet, "/users/me/history", nil, token)
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, page["items"])

	for _, req := range []struct{ method, path string }{
		{http.MethodGet, "/users/me/history"},
		{http.MethodDelete, "/users/me/history"},
		{http.MethodDelete, "/users/me/history/" + kept.String()},
		{http.MethodGet, "/users/me/history/pause"},
	} {
		code, _ := e.do(t, req.method, req.path, nil, "")
		assert.Equal(t, http.StatusUnauthorized, code, req.path)
	}
}

// A page of history carries each entry's video and its channel, from one
// call to each provider: a deleted video's entry is dropped, one the viewer
// may no longer watch is kept undescribed, and a channel users no longer has
// leaves only its identifier.
func TestHistoryEntriesCarryTheirVideos(t *testing.T) {
	e := newEnv(t, api.Options{})
	viewer, other := uuid.NewV7(), uuid.NewV7()
	channel, orphanChannel := e.users.Add("alpha"), uuid.NewV7()
	published := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

	full := uuid.NewV7()
	e.video.Put(&videocontract.Video{
		Id:              full.String(),
		ChannelId:       channel.String(),
		Title:           "Full",
		ThumbnailUrl:    "https://img.example/full.jpg",
		DurationSeconds: 61,
		PublishedAt:     timestamppb.New(published),
		Visibility:      videocontract.Visibility_VISIBILITY_PUBLIC,
	}, other)
	sibling := uuid.NewV7()
	e.video.Put(&videocontract.Video{
		Id: sibling.String(), ChannelId: channel.String(), Title: "Sibling",
	}, other)
	orphaned := e.video.Add(orphanChannel)
	unattributed := uuid.NewV7()
	e.video.Put(&videocontract.Video{Id: unattributed.String(), Title: "Unattributed"}, other)
	hidden := e.video.AddWith(channel, other, videocontract.Visibility_VISIBILITY_PRIVATE)
	own := e.video.AddWith(channel, viewer, videocontract.Visibility_VISIBILITY_PRIVATE)
	deleted := e.video.Add(channel)

	now := time.Now()
	order := []uuid.UUID{full, sibling, orphaned, unattributed, hidden, own, deleted}
	for i, v := range order {
		e.view(t, viewer, v, now.Add(-time.Duration(i)*time.Minute))
	}
	e.video.Remove(deleted)

	code, page := e.do(t, http.MethodGet, "/users/me/history", nil, viewer.String())
	require.Equal(t, http.StatusOK, code, page)
	items := page["items"].([]any)
	require.Len(t, items, 6, "the deleted video's entry is dropped")
	byID := map[string]map[string]any{}
	for _, it := range items {
		entry := it.(map[string]any)
		byID[entry["videoId"].(string)] = entry
	}
	assert.NotContains(t, byID, deleted.String())

	assert.Equal(t, false, byID[full.String()]["unavailable"])
	assert.Equal(t, map[string]any{
		"title":            "Full",
		"thumbnailUrl":     "https://img.example/full.jpg",
		"durationSeconds":  float64(61),
		"publishedAt":      "2026-03-04T05:06:07Z",
		"channelId":        channel.String(),
		"channelTitle":     "alpha",
		"channelHandle":    "@alpha",
		"channelAvatarUrl": "https://img.example/alpha.png",
	}, byID[full.String()]["video"])

	assert.Equal(t, map[string]any{
		"title":            "Sibling",
		"channelId":        channel.String(),
		"channelTitle":     "alpha",
		"channelHandle":    "@alpha",
		"channelAvatarUrl": "https://img.example/alpha.png",
	}, byID[sibling.String()]["video"], "what the video lacks is absent, not empty")

	assert.Equal(t, map[string]any{"title": "", "channelId": orphanChannel.String()},
		byID[orphaned.String()]["video"], "users no longer has the channel")

	assert.Equal(t, map[string]any{"title": "Unattributed"}, byID[unattributed.String()]["video"])

	assert.Equal(t, true, byID[hidden.String()]["unavailable"])
	assert.NotContains(t, byID[hidden.String()], "video", "nothing the owner hid is described")
	assert.Equal(t, false, byID[own.String()]["unavailable"], "the owner may watch their own")
	assert.Contains(t, byID[own.String()], "video")

	get, visible := e.video.Calls()
	assert.Equal(t, 1, get, "one GetVideos for the page")
	assert.Equal(t, 1, visible, "one IsVisibleTo for the page")
	calls, asked := e.users.Calls()
	assert.Equal(t, 1, calls, "one GetChannels for the page")
	assert.ElementsMatch(t, []string{channel.String(), orphanChannel.String()}, asked,
		"only the shown videos' channels, each once")

	// An empty page asks nobody.
	code, page = e.do(t, http.MethodGet, "/users/me/history", nil, other.String())
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, page["items"])
	get, visible = e.video.Calls()
	calls, _ = e.users.Calls()
	assert.Equal(t, []int{1, 1, 1}, []int{get, visible, calls})
}

// Each provider failing degrades the page rather than failing it, and never
// describes a video whose visibility is unknown.
func TestHistoryHydrationDegrades(t *testing.T) {
	e := newEnv(t, api.Options{})
	viewer := uuid.NewV7()
	channel := e.users.Add("alpha")
	kept, deleted := e.video.Add(channel), e.video.Add(channel)
	e.view(t, viewer, kept, time.Now())
	e.view(t, viewer, deleted, time.Now().Add(-time.Minute))
	e.video.Remove(deleted)

	list := func() []map[string]any {
		t.Helper()
		code, page := e.do(t, http.MethodGet, "/users/me/history", nil, viewer.String())
		require.Equal(t, http.StatusOK, code, page)
		var out []map[string]any
		for _, it := range page["items"].([]any) {
			out = append(out, it.(map[string]any))
		}
		return out
	}

	e.users.SetErr(engagementtest.Unavailable)
	items := list()
	require.Len(t, items, 1)
	assert.Equal(t, false, items[0]["unavailable"])
	assert.Equal(t, map[string]any{"title": "", "channelId": channel.String()}, items[0]["video"],
		"the video without its channel's name")
	e.users.SetErr(nil)

	e.video.SetErrs(nil, engagementtest.Unavailable)
	items = list()
	require.Len(t, items, 1, "a deleted video is still known to be gone")
	assert.Equal(t, kept.String(), items[0]["videoId"])
	assert.NotContains(t, items[0], "video", "not described while visibility is unknown")
	assert.NotContains(t, items[0], "unavailable")

	e.video.SetErrs(engagementtest.Unavailable, nil)
	items = list()
	require.Len(t, items, 2, "served as stored")
	for _, it := range items {
		assert.NotContains(t, it, "video")
		assert.NotContains(t, it, "unavailable")
	}
}

func TestErasedAccountsAreForbidden(t *testing.T) {
	e := newEnv(t, api.Options{})
	user := uuid.NewV7()
	video := e.video.Add(uuid.NewV7()).String()
	require.NoError(t, pg.InTx(t.Context(), e.db.DB, func(tx *sql.Tx) error {
		return e.store.DeleteProfile(t.Context(), tx, models.ProfileDeletion{UserID: user})
	}))

	code, _ := e.do(
		t,
		http.MethodPut,
		"/videos/"+video+"/rating",
		map[string]any{"rating": "like"},
		user.String(),
	)
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = e.do(
		t,
		http.MethodPut,
		"/channels/"+uuid.NewV7().String()+"/subscription",
		nil,
		user.String(),
	)
	assert.Equal(t, http.StatusForbidden, code)
}

// A database failure is a 500 with its detail withheld, on every endpoint.
func TestStoreFailuresAreInternalErrors(t *testing.T) {
	e := newEnv(t, api.Options{PublicSubscriberLists: true})
	viewer := uuid.NewV7().String()
	video := e.video.Add(uuid.NewV7()).String()
	channel := uuid.NewV7().String()
	require.NoError(t, e.db.Close())

	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/videos/" + video + "/rating", map[string]any{"rating": "like"}},
		{http.MethodDelete, "/videos/" + video + "/rating", nil},
		{http.MethodGet, "/videos/" + video + "/stats", nil},
		{http.MethodPut, "/channels/" + channel + "/subscription", nil},
		{http.MethodGet, "/channels/" + channel + "/subscription", nil},
		{http.MethodDelete, "/channels/" + channel + "/subscription", nil},
		{http.MethodGet, "/channels/" + channel + "/subscribers", nil},
		{http.MethodGet, "/users/me/subscriptions", nil},
		{http.MethodGet, "/users/me/history", nil},
		{http.MethodDelete, "/users/me/history", nil},
		{http.MethodDelete, "/users/me/history/" + video, nil},
		{http.MethodPut, "/users/me/history/pause", map[string]any{"paused": true}},
		{http.MethodGet, "/users/me/history/pause", nil},
	} {
		code, _ := e.do(t, req.method, req.path, req.body, viewer)
		assert.Equal(t, http.StatusInternalServerError, code, req.method+" "+req.path)
	}
}

func TestStatsViewerRatingFailureIsAnInternalError(t *testing.T) {
	e := newEnv(t, api.Options{})
	video := e.video.Add(uuid.NewV7()).String()
	// Only the second query, the viewer's own rating, can fail this way.
	e.db.MustExec(t, `alter table engagement.ratings rename to ratings_gone`)

	code, _ := e.do(t, http.MethodGet, "/videos/"+video+"/stats", nil, uuid.NewV7().String())
	assert.Equal(t, http.StatusInternalServerError, code)
	code, _ = e.do(t, http.MethodGet, "/videos/"+video+"/stats", nil, "")
	assert.Equal(t, http.StatusOK, code, "an anonymous viewer never reads ratings")
}

// The generated server refuses anonymous calls to these before they reach the
// handler; called directly, the handler still refuses them itself.
func TestHandlersRequireACallerWhenCalledDirectly(t *testing.T) {
	s := api.NewService(nil, nil, nil, nil, nil, api.Options{})
	ctx := t.Context()

	calls := map[string]func() error{
		"SetVideoRating": func() error {
			_, err := s.SetVideoRating(ctx, api.SetVideoRatingRequest{})
			return err
		},
		"DeleteVideoRating": func() error {
			_, err := s.DeleteVideoRating(ctx, api.DeleteVideoRatingRequest{})
			return err
		},
		"Subscribe": func() error {
			_, err := s.Subscribe(ctx, api.SubscribeRequest{})
			return err
		},
		"GetSubscription": func() error {
			_, err := s.GetSubscription(ctx, api.GetSubscriptionRequest{})
			return err
		},
		"Unsubscribe": func() error {
			_, err := s.Unsubscribe(ctx, api.UnsubscribeRequest{})
			return err
		},
		"ListSubscriptions": func() error {
			_, err := s.ListSubscriptions(ctx, api.ListSubscriptionsRequest{})
			return err
		},
		"ListHistory": func() error {
			_, err := s.ListHistory(ctx, api.ListHistoryRequest{})
			return err
		},
		"ClearHistory": func() error {
			_, err := s.ClearHistory(ctx, api.ClearHistoryRequest{})
			return err
		},
		"DeleteHistoryEntry": func() error {
			_, err := s.DeleteHistoryEntry(ctx, api.DeleteHistoryEntryRequest{})
			return err
		},
		"SetHistoryPaused": func() error {
			_, err := s.SetHistoryPaused(ctx, api.SetHistoryPausedRequest{})
			return err
		},
		"GetHistoryPaused": func() error {
			_, err := s.GetHistoryPaused(ctx, api.GetHistoryPausedRequest{})
			return err
		},
	}
	for name, call := range calls {
		var problem interface{ StatusCode() int }
		require.ErrorAs(t, call(), &problem, name)
		assert.Equal(t, http.StatusUnauthorized, problem.StatusCode(), name)
	}
}
