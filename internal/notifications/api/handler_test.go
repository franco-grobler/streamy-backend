package api_test

import (
	"bytes"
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

	"github.com/franco-grobler/streamy-backend/internal/notifications/api"
	nt "github.com/franco-grobler/streamy-backend/internal/notifications/notificationstest"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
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
	*nt.Env
	server *httptest.Server
	tokens tokens
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	e := nt.New(t)
	h := &harness{Env: e, tokens: tokens{}}
	h.server = httptest.NewServer(api.NewServer(api.NewService(e.Service), authn.New(h.tokens, "")))
	t.Cleanup(h.server.Close)

	return h
}

// user returns a token and its user.
func (h *harness) user() (string, uuid.UUID) {
	id := uuid.NewV7()
	token := "token-" + id.String()
	h.tokens[token] = id

	return token, id
}

type response struct {
	status int
	body   map[string]any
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
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	if len(raw) > 0 && raw[0] == '{' {
		require.NoError(t, json.Unmarshal(raw, &out.body))
	}

	return out
}

func items(t *testing.T, r response) []map[string]any {
	t.Helper()
	raw, ok := r.body["items"].([]any)
	require.True(t, ok, "%v has no items", r.body)
	out := make([]map[string]any, len(raw))
	for i, v := range raw {
		out[i] = v.(map[string]any)
	}

	return out
}

// subscribers gives the user's channel n new subscribers, so their inbox
// has n notifications.
func (h *harness) subscribers(t *testing.T, user uuid.UUID, n int) uuid.UUID {
	t.Helper()
	channel := h.Users.Channel(user, "Mine")
	for range n {
		nt.Apply(t, h.Env, engagementcontract.SubjectSubscriptionCreated,
			&engagementcontract.EngagementSubscriptionCreated{
				ChannelId: channel.String(), SubscriberId: uuid.NewV7().String(),
			}, h.Service.OnSubscriptionCreated)
	}

	return channel
}

// Every endpoint needs a caller.
func TestEveryEndpointRequiresAuthentication(t *testing.T) {
	h := newHarness(t)
	id := uuid.NewV7().String()

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/notifications"},
		{http.MethodGet, "/notifications/unread-count"},
		{http.MethodPost, "/notifications/read-all"},
		{http.MethodPost, "/notifications/" + id + "/read"},
		{http.MethodDelete, "/notifications/" + id},
		{http.MethodGet, "/users/me/notification-preferences"},
		{http.MethodPut, "/users/me/notification-preferences"},
		{http.MethodPost, "/users/me/devices"},
		{http.MethodDelete, "/users/me/devices/" + id},
		{http.MethodGet, "/channels/" + id + "/notification-subscription"},
		{http.MethodPut, "/channels/" + id + "/notification-subscription"},
		{http.MethodDelete, "/channels/" + id + "/notification-subscription"},
	} {
		res := h.do(t, route.method, route.path, "", nil)
		assert.Equal(t, http.StatusUnauthorized, res.status, "%s %s", route.method, route.path)
		res = h.do(t, route.method, route.path, "forged", nil)
		assert.Equal(t, http.StatusUnauthorized, res.status, "%s %s", route.method, route.path)
	}
}

func TestInboxEndpoints(t *testing.T) {
	h := newHarness(t)
	token, user := h.user()
	channel := h.subscribers(t, user, 3)

	res := h.do(t, http.MethodGet, "/notifications/unread-count", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, 3.0, res.body["count"])

	res = h.do(t, http.MethodGet, "/notifications?limit=2", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	page := items(t, res)
	require.Len(t, page, 2)
	assert.Equal(t, "new-subscriber", page[0]["kind"])
	assert.Equal(t, false, page[0]["read"])
	assert.Equal(t, channel.String(), page[0]["channelId"])
	assert.Equal(t, "Mine", page[0]["title"], "hydrated from users")
	cursor, ok := res.body["nextCursor"].(string)
	require.True(t, ok)

	res = h.do(t, http.MethodGet, "/notifications?limit=2&cursor="+cursor, token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, items(t, res), 1)
	assert.NotContains(t, res.body, "nextCursor")

	first := page[0]["id"].(string)
	res = h.do(t, http.MethodPost, "/notifications/"+first+"/read", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, true, res.body["read"])
	assert.Equal(t, first, res.body["id"])

	res = h.do(t, http.MethodGet, "/notifications?unreadOnly=true", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Len(t, items(t, res), 2)

	res = h.do(t, http.MethodDelete, "/notifications/"+page[1]["id"].(string), token, nil)
	assert.Equal(t, http.StatusNoContent, res.status)

	res = h.do(t, http.MethodPost, "/notifications/read-all", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, 0.0, res.body["count"])

	// Another user's notification, and one that does not exist, are not
	// found.
	other, _ := h.user()
	res = h.do(t, http.MethodPost, "/notifications/"+first+"/read", other, nil)
	assert.Equal(t, http.StatusNotFound, res.status)
	res = h.do(t, http.MethodDelete, "/notifications/"+first, other, nil)
	assert.Equal(t, http.StatusNotFound, res.status)

	// Validation happens before the handler.
	for _, path := range []string{
		"/notifications?limit=0", "/notifications?limit=101", "/notifications?unreadOnly=maybe",
		"/notifications?cursor=not-ours", "/notifications?cursor=" + "aGVsbG8",
	} {
		res = h.do(t, http.MethodGet, path, token, nil)
		assert.Equal(t, http.StatusUnprocessableEntity, res.status, path)
	}
	res = h.do(t, http.MethodPost, "/notifications/not-a-uuid/read", token, nil)
	assert.Equal(t, http.StatusUnprocessableEntity, res.status)
}

// A comment notification is labelled with the video, and the inbox still
// renders when video and users are down.
func TestInboxDegradesWithoutHydration(t *testing.T) {
	h := newHarness(t)
	token, creator := h.user()
	channel := h.Users.Channel(creator, "Creator")
	video := h.Video.Add(channel, "My video")
	nt.Apply(
		t,
		h.Env,
		commentscontract.SubjectCommentCreated,
		&commentscontract.CommentsCommentCreated{
			CommentId: uuid.NewV7().
				String(),
			VideoId:         video.String(),
			VideoChannelId:  channel.String(),
			AuthorChannelId: h.Users.Channel(uuid.NewV7(), "Fan").String(),
		},
		h.Service.OnCommentCreated,
	)

	res := h.do(t, http.MethodGet, "/notifications", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	got := items(t, res)[0]
	assert.Equal(t, "comment-on-video", got["kind"])
	assert.Equal(t, "My video", got["title"])
	assert.Contains(t, got["thumbnailUrl"], video.String())
	assert.Equal(t, video.String(), got["videoId"])
	assert.NotEmpty(t, got["commentId"])

	h.Video.SetErr(nt.Unavailable)
	h.Users.SetErr(nt.Unavailable)
	res = h.do(t, http.MethodGet, "/notifications", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	got = items(t, res)[0]
	assert.NotContains(t, got, "title")
	assert.Equal(t, "comment-on-video", got["kind"])
}

func TestPreferencesEndpoints(t *testing.T) {
	h := newHarness(t)
	token, _ := h.user()

	res := h.do(t, http.MethodGet, "/users/me/notification-preferences", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "personalised", res.body["defaultLevel"])
	assert.Equal(t, true, res.body["push"])

	res = h.do(t, http.MethodPut, "/users/me/notification-preferences", token, map[string]any{
		"defaultLevel": "all", "kinds": map[string]bool{"comment-reply": false},
		"push": false, "email": true, "quietHoursStart": "22:00", "quietHoursEnd": "07:00",
		"timeZone": "Europe/London",
	})
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "all", res.body["defaultLevel"])
	assert.Equal(t, map[string]any{"comment-reply": false}, res.body["kinds"])
	assert.Equal(t, "22:00", res.body["quietHoursStart"])
	assert.Equal(t, "Europe/London", res.body["timeZone"])

	res = h.do(t, http.MethodGet, "/users/me/notification-preferences", token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, false, res.body["push"])
	assert.Equal(t, true, res.body["email"])

	// Replaced whole: omitted fields return to their defaults.
	res = h.do(t, http.MethodPut, "/users/me/notification-preferences", token,
		map[string]any{"defaultLevel": "none"})
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, true, res.body["push"])
	assert.NotContains(t, res.body, "quietHoursStart")

	for name, body := range map[string]any{
		"missing level":  map[string]any{"push": true},
		"unknown level":  map[string]any{"defaultLevel": "loud"},
		"bad time":       map[string]any{"defaultLevel": "all", "quietHoursStart": "7pm"},
		"unknown kind":   map[string]any{"defaultLevel": "all", "kinds": map[string]bool{"spam": true}},
		"bad zone":       map[string]any{"defaultLevel": "all", "timeZone": "Nowhere/Land"},
		"half quiet":     map[string]any{"defaultLevel": "all", "quietHoursStart": "22:00"},
		"not json":       "{",
		"no body at all": nil,
	} {
		res = h.do(t, http.MethodPut, "/users/me/notification-preferences", token, body)
		assert.Equal(t, http.StatusUnprocessableEntity, res.status, name)
	}
}

func TestDeviceEndpoints(t *testing.T) {
	h := newHarness(t)
	token, _ := h.user()

	res := h.do(t, http.MethodPost, "/users/me/devices", token,
		map[string]any{"platform": "ios", "token": "apns-1", "name": "Phone"})
	require.Equal(t, http.StatusCreated, res.status)
	assert.Equal(t, "ios", res.body["platform"])
	assert.Equal(t, "Phone", res.body["name"])
	assert.NotEmpty(t, res.body["registeredAt"])
	assert.NotContains(t, res.body, "token", "the token is not echoed")
	id := res.body["id"].(string)

	again := h.do(t, http.MethodPost, "/users/me/devices", token,
		map[string]any{"platform": "ios", "token": "apns-1"})
	require.Equal(t, http.StatusCreated, again.status)
	assert.Equal(t, id, again.body["id"], "the same token is the same device")

	for _, body := range []any{
		map[string]any{"platform": "palm", "token": "x"},
		map[string]any{"platform": "web", "token": ""},
		map[string]any{"platform": "web"},
	} {
		res = h.do(t, http.MethodPost, "/users/me/devices", token, body)
		assert.Equal(t, http.StatusUnprocessableEntity, res.status, body)
	}

	other, _ := h.user()
	res = h.do(t, http.MethodDelete, "/users/me/devices/"+id, other, nil)
	assert.Equal(t, http.StatusNotFound, res.status)
	res = h.do(t, http.MethodDelete, "/users/me/devices/"+id, token, nil)
	assert.Equal(t, http.StatusNoContent, res.status)
	res = h.do(t, http.MethodDelete, "/users/me/devices/"+id, token, nil)
	assert.Equal(t, http.StatusNotFound, res.status)
}

func TestLevelEndpoints(t *testing.T) {
	h := newHarness(t)
	token, _ := h.user()
	channel := h.Users.Channel(uuid.NewV7(), "Channel").String()
	path := "/channels/" + channel + "/notification-subscription"

	// A channel never set follows the caller's default, and has no level.
	res := h.do(t, http.MethodGet, path, token, nil)
	assert.Equal(t, http.StatusNotFound, res.status)
	assert.Contains(t, res.body["detail"], "follows the default level")

	res = h.do(t, http.MethodPut, path, token, map[string]any{"level": "all"})
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, channel, res.body["channelId"])
	assert.Equal(t, "all", res.body["level"])

	res = h.do(t, http.MethodGet, path, token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, map[string]any{"channelId": channel, "level": "all"}, res.body)

	res = h.do(t, http.MethodPut, path, token, map[string]any{"level": "none"})
	require.Equal(t, http.StatusOK, res.status)
	res = h.do(t, http.MethodGet, path, token, nil)
	require.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, "none", res.body["level"], "the latest level is the one read")

	// A level is the caller's own: another viewer's channel follows theirs.
	other, _ := h.user()
	res = h.do(t, http.MethodGet, path, other, nil)
	assert.Equal(t, http.StatusNotFound, res.status)

	res = h.do(t, http.MethodDelete, path, token, nil)
	assert.Equal(t, http.StatusNoContent, res.status)
	res = h.do(t, http.MethodGet, path, token, nil)
	assert.Equal(t, http.StatusNotFound, res.status, "a reset channel follows the default")

	unknown := "/channels/" + uuid.NewV7().String() + "/notification-subscription"
	res = h.do(t, http.MethodGet, unknown, token, nil)
	assert.Equal(t, http.StatusNotFound, res.status)
	res = h.do(t, http.MethodPut, unknown, token, map[string]any{"level": "none"})
	assert.Equal(t, http.StatusNotFound, res.status)
	res = h.do(t, http.MethodDelete, unknown, token, nil)
	assert.Equal(t, http.StatusNotFound, res.status)

	res = h.do(t, http.MethodPut, path, token, map[string]any{"level": "loud"})
	assert.Equal(t, http.StatusUnprocessableEntity, res.status)
	res = h.do(t, http.MethodPut, path, token, map[string]any{})
	assert.Equal(t, http.StatusUnprocessableEntity, res.status)
}

// A failure the handler does not recognise is a 500 with its detail
// withheld.
func TestUnexpectedFailuresAre500s(t *testing.T) {
	h := newHarness(t)
	token, _ := h.user()
	h.Exec(t, `drop table notification.preferences cascade`)
	h.Exec(t, `drop table notification.unread_counts cascade`)

	for _, route := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/users/me/notification-preferences", nil},
		{http.MethodPut, "/users/me/notification-preferences", map[string]any{"defaultLevel": "all"}},
		{http.MethodGet, "/notifications/unread-count", nil},
		{http.MethodPost, "/notifications/read-all", nil},
	} {
		res := h.do(t, route.method, route.path, token, route.body)
		assert.Equal(t, http.StatusInternalServerError, res.status, route.path)
	}

	h.Exec(t, `drop table notification.devices cascade`)
	res := h.do(t, http.MethodPost, "/users/me/devices", token,
		map[string]any{"platform": "web", "token": "x"})
	assert.Equal(t, http.StatusInternalServerError, res.status)

	h.Exec(t, `drop table notification.notifications cascade`)
	res = h.do(t, http.MethodGet, "/notifications", token, nil)
	assert.Equal(t, http.StatusInternalServerError, res.status)

	h.Exec(t, `drop table notification.subscriptions cascade`)
	res = h.do(t, http.MethodGet,
		"/channels/"+uuid.NewV7().String()+"/notification-subscription", token, nil)
	assert.Equal(t, http.StatusInternalServerError, res.status)
}

// Called without the generated server's authentication, every method still
// refuses an anonymous caller.
func TestHandlerRequiresACaller(t *testing.T) {
	s := api.NewService(nil)
	ctx := t.Context()

	errs := []error{}
	collect := func(_ any, err error) { errs = append(errs, err) }
	collect(s.ListNotifications(ctx, api.ListNotificationsRequest{}))
	collect(s.GetUnreadCount(ctx, api.GetUnreadCountRequest{}))
	collect(s.MarkAllRead(ctx, api.MarkAllReadRequest{}))
	collect(s.DismissNotification(ctx, api.DismissNotificationRequest{}))
	collect(s.MarkRead(ctx, api.MarkReadRequest{}))
	collect(s.GetNotificationPreferences(ctx, api.GetNotificationPreferencesRequest{}))
	collect(s.ReplaceNotificationPreferences(ctx, api.ReplaceNotificationPreferencesRequest{}))
	collect(s.RegisterDevice(ctx, api.RegisterDeviceRequest{}))
	collect(s.DeregisterDevice(ctx, api.DeregisterDeviceRequest{}))
	collect(s.GetNotificationLevel(ctx, api.GetNotificationLevelRequest{}))
	collect(s.SetNotificationLevel(ctx, api.SetNotificationLevelRequest{}))
	collect(s.ResetNotificationLevel(ctx, api.ResetNotificationLevelRequest{}))

	for i, err := range errs {
		var p *apierr.Problem
		require.ErrorAs(t, err, &p, i)
		assert.Equal(t, http.StatusUnauthorized, p.StatusCode(), i)
	}
}
