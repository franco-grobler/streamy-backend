package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/comments/api"
	"github.com/franco-grobler/streamy-backend/internal/comments/commentstest"
	"github.com/franco-grobler/streamy-backend/internal/comments/services"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// env is a video owned by a creator, a viewer with a channel, and a user
// without one, served through the generated server.
type env struct {
	db     *pgtest.DB
	users  *commentstest.Users
	video  *commentstest.Video
	server http.Handler

	creator, viewer, nobody string
	creatorChannel          uuid.UUID
	viewerChannel           uuid.UUID
	videoID                 string
}

func newEnv(t *testing.T) *env {
	t.Helper()

	db := commentstest.NewDB(t)
	ob, err := outbox.New("comments")
	require.NoError(t, err)
	store := services.NewStore(db.DB, ob, nil)

	e := &env{db: db, users: commentstest.NewUsers(), video: commentstest.NewVideo()}
	e.server = api.NewServer(
		api.NewService(store, store, e.users, e.video),
		commentstest.Authenticator{},
	)

	creator, viewer := uuid.NewV7(), uuid.NewV7()
	e.creator, e.viewer, e.nobody = creator.String(), viewer.String(), uuid.NewV7().String()
	e.creatorChannel = e.users.Add(creator, "@creator")
	e.viewerChannel = e.users.Add(viewer, "@viewer")
	e.videoID = e.video.Add(e.creatorChannel, creator).String()

	return e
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
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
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

// post writes a comment, or a reply when parent is set, and returns its id.
func (e *env) post(t *testing.T, token, text, parent string) (int, map[string]any) {
	t.Helper()
	path := "/videos/" + e.videoID + "/comments"
	if parent != "" {
		path = "/comments/" + parent + "/replies"
	}
	return e.do(t, http.MethodPost, path, map[string]any{"text": text}, token)
}

func (e *env) mustPost(t *testing.T, token, text, parent string) string {
	t.Helper()
	code, body := e.post(t, token, text, parent)
	require.Equal(t, http.StatusCreated, code, body)
	return body["id"].(string)
}

func items(body map[string]any) []map[string]any {
	raw, _ := body["items"].([]any)
	out := make([]map[string]any, len(raw))
	for i, r := range raw {
		out[i] = r.(map[string]any)
	}
	return out
}

func TestThreadIsHydratedInOneBatchedCall(t *testing.T) {
	e := newEnv(t)
	top := e.mustPost(t, e.viewer, "hello", "")
	e.mustPost(t, e.creator, "thanks", "")
	e.mustPost(t, e.viewer, "again", "")
	e.mustPost(t, e.creator, "a reply", top)

	before, _ := e.users.Calls()
	code, body := e.do(t, http.MethodGet, "/videos/"+e.videoID+"/comments?sort=recency", nil, "")
	require.Equal(t, http.StatusOK, code, body)
	after, _ := e.users.Calls()

	got := items(body)
	require.Len(t, got, 3)
	assert.Equal(t, 1, after-before, "one GetChannels per page, whatever its size")
	batches := e.users.Batches()
	assert.Equal(t, 2, batches[len(batches)-1], "distinct authors only")

	author := got[0]["author"].(map[string]any)
	assert.Equal(t, "@viewer", author["handle"])
	assert.Equal(t, "viewer", author["title"])
	assert.NotEmpty(t, author["avatarUrl"])
	assert.EqualValues(t, 1, got[2]["replyCount"])

	code, replies := e.do(t, http.MethodGet, "/comments/"+top+"/replies", nil, e.viewer)
	require.Equal(t, http.StatusOK, code, replies)
	require.Len(t, items(replies), 1)
	assert.Equal(t, "@creator", items(replies)[0]["author"].(map[string]any)["handle"])
	assert.Equal(t, top, items(replies)[0]["parentId"])
}

// When users fails, a thread renders without author names rather than
// failing: the degradation rule for every hydration port.
func TestThreadDegradesWithoutUsers(t *testing.T) {
	e := newEnv(t)
	top := e.mustPost(t, e.viewer, "hello", "")
	e.mustPost(t, e.viewer, "reply", top)
	e.users.SetErrs(commentstest.Unavailable, nil)

	for _, path := range []string{
		"/videos/" + e.videoID + "/comments",
		"/comments/" + top + "/replies",
	} {
		code, body := e.do(t, http.MethodGet, path, nil, "")
		require.Equal(t, http.StatusOK, code, body)
		require.Len(t, items(body), 1)
		assert.NotContains(t, items(body)[0], "author")
		assert.Equal(t, e.viewerChannel.String(), items(body)[0]["authorChannelId"])
	}

	code, body := e.do(t, http.MethodGet, "/comments/"+top, nil, "")
	require.Equal(t, http.StatusOK, code, body)
	assert.NotContains(t, body, "author")
	assert.Equal(t, "hello", body["text"])

	code, body = e.do(
		t,
		http.MethodPut,
		"/comments/"+top+"/rating",
		map[string]any{"rating": "like"},
		e.viewer,
	)
	require.Equal(t, http.StatusOK, code, body)
	assert.NotContains(t, body, "author")
}

func TestThreadVisibilityFollowsTheVideo(t *testing.T) {
	e := newEnv(t)
	top := e.mustPost(t, e.viewer, "hello", "")

	private := e.video.AddWith(e.creatorChannel, uuid.MustParse(e.creator), videocontract.Visibility_VISIBILITY_PRIVATE).
		String()
	code, _ := e.do(t, http.MethodGet, "/videos/"+private+"/comments", nil, e.viewer)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodGet, "/videos/"+private+"/comments", nil, e.creator)
	assert.Equal(t, http.StatusOK, code, "the owner still sees their private video's thread")
	code, _ = e.do(
		t,
		http.MethodPost,
		"/videos/"+private+"/comments",
		map[string]any{"text": "x"},
		e.viewer,
	)
	assert.Equal(t, http.StatusNotFound, code)

	e.video.SetVisibility(uuid.MustParse(e.videoID), videocontract.Visibility_VISIBILITY_PRIVATE)
	for _, path := range []string{"/videos/" + e.videoID + "/comments", "/comments/" + top, "/comments/" + top + "/replies"} {
		code, _ := e.do(t, http.MethodGet, path, nil, e.viewer)
		assert.Equal(t, http.StatusNotFound, code, path)
	}

	// A video service that cannot answer is not guessed at.
	e.video.SetErrs(nil, commentstest.Unavailable)
	code, _ = e.do(t, http.MethodGet, "/videos/"+e.videoID+"/comments", nil, "")
	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestWritingComments(t *testing.T) {
	e := newEnv(t)

	code, body := e.post(t, e.viewer, "first", "")
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, "published", body["state"])
	assert.Equal(t, e.videoID, body["videoId"])
	assert.Equal(t, "@viewer", body["author"].(map[string]any)["handle"])
	top := body["id"].(string)

	// A reply to a reply attaches to the top-level parent and names whom it
	// answers.
	reply := e.mustPost(t, e.creator, "reply", top)
	code, body = e.post(t, e.viewer, "reply to the reply", reply)
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, top, body["parentId"])
	assert.Equal(t, e.creatorChannel.String(), body["replyToChannelId"])

	explicit := uuid.NewV7().String()
	code, body = e.do(t, http.MethodPost, "/comments/"+top+"/replies",
		map[string]any{"text": "to someone", "replyToChannelId": explicit}, e.viewer)
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, explicit, body["replyToChannelId"])

	code, _ = e.post(t, e.nobody, "no channel", "")
	assert.Equal(t, http.StatusForbidden, code, "a comment is published as a channel")
	code, _ = e.post(t, "", "anonymous", "")
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _ = e.do(
		t,
		http.MethodPost,
		"/videos/"+e.videoID+"/comments",
		map[string]any{"text": ""},
		e.viewer,
	)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
	code, _ = e.post(t, e.viewer, "orphan", uuid.NewV7().String())
	assert.Equal(t, http.StatusNotFound, code)

	missing := e.video.Add(e.creatorChannel, uuid.MustParse(e.creator))
	e.video.Remove(missing)
	code, _ = e.do(
		t,
		http.MethodPost,
		"/videos/"+missing.String()+"/comments",
		map[string]any{"text": "x"},
		e.viewer,
	)
	assert.Equal(t, http.StatusNotFound, code)

	// Outages on the write path fail rather than guess.
	e.users.SetErrs(nil, commentstest.Unavailable)
	code, _ = e.post(t, e.viewer, "x", "")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	e.users.SetErrs(nil, nil)
	e.video.SetErrs(commentstest.Unavailable, nil)
	code, _ = e.post(t, e.viewer, "x", "")
	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestHeldCommentsAreSeenOnlyByAuthorAndCreator(t *testing.T) {
	e := newEnv(t)
	code, _ := e.do(t, http.MethodPut, "/channels/"+e.creatorChannel.String()+"/comment-settings",
		map[string]any{"policy": "hold-all"}, e.creator)
	require.Equal(t, http.StatusOK, code)

	code, body := e.post(t, e.viewer, "please approve", "")
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, "held", body["state"])
	held := body["id"].(string)

	code, _ = e.do(t, http.MethodGet, "/comments/"+held, nil, e.viewer)
	assert.Equal(t, http.StatusOK, code, "the author")
	code, _ = e.do(t, http.MethodGet, "/comments/"+held, nil, e.creator)
	assert.Equal(t, http.StatusOK, code, "the creator")
	code, _ = e.do(t, http.MethodGet, "/comments/"+held, nil, e.nobody)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodGet, "/comments/"+held, nil, "")
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodGet, "/comments/"+uuid.NewV7().String(), nil, "")
	assert.Equal(t, http.StatusNotFound, code)

	code, thread := e.do(t, http.MethodGet, "/videos/"+e.videoID+"/comments", nil, "")
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, items(thread))

	e.users.SetErrs(nil, commentstest.Unavailable)
	code, _ = e.do(t, http.MethodGet, "/comments/"+held, nil, e.nobody)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	e.users.SetErrs(nil, nil)

	code, _ = e.do(t, http.MethodPut, "/channels/"+e.creatorChannel.String()+"/comment-settings",
		map[string]any{"policy": "disabled"}, e.creator)
	require.Equal(t, http.StatusOK, code)
	code, _ = e.post(t, e.viewer, "refused", "")
	assert.Equal(t, http.StatusForbidden, code)
}

func TestModerationQueueAndDecisions(t *testing.T) {
	e := newEnv(t)
	channel := e.creatorChannel.String()
	code, settings := e.do(
		t,
		http.MethodPut,
		"/channels/"+channel+"/comment-settings",
		map[string]any{
			"policy": "open", "blockedWords": []string{"Spam"}, "holdSuspected": true,
		},
		e.creator,
	)
	require.Equal(t, http.StatusOK, code, settings)
	assert.Equal(t, []any{"spam"}, settings["blockedWords"])

	first := e.mustPost(t, e.viewer, "buy SPAM now", "")
	second := e.mustPost(t, e.viewer, "more spam", "")
	published := e.mustPost(t, e.viewer, "a fine comment", "")
	code, _ = e.do(t, http.MethodPost, "/comments/"+published+"/report",
		map[string]any{"reason": "harassment", "detail": "rude"}, e.nobody)
	require.Equal(t, http.StatusAccepted, code)

	code, queue := e.do(
		t,
		http.MethodGet,
		"/channels/"+channel+"/moderation/comments?limit=2",
		nil,
		e.creator,
	)
	require.Equal(t, http.StatusOK, code, queue)
	got := items(queue)
	require.Len(t, got, 2)
	assert.Equal(t, "blocked-word", got[0]["reason"])
	assert.Equal(t, first, got[0]["comment"].(map[string]any)["id"])
	assert.Equal(
		t,
		"@viewer",
		got[0]["comment"].(map[string]any)["author"].(map[string]any)["handle"],
	)
	code, rest := e.do(
		t,
		http.MethodGet,
		"/channels/"+channel+"/moderation/comments?cursor="+queue["nextCursor"].(string),
		nil,
		e.creator,
	)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, items(rest), 1)
	assert.Equal(t, "reported", items(rest)[0]["reason"])
	assert.EqualValues(t, 1, items(rest)[0]["reportCount"])
	assert.Equal(t, []any{"harassment"}, items(rest)[0]["reportReasons"])

	code, reported := e.do(
		t,
		http.MethodGet,
		"/channels/"+channel+"/moderation/comments?reason=reported",
		nil,
		e.creator,
	)
	require.Equal(t, http.StatusOK, code)
	assert.Len(t, items(reported), 1)
	code, _ = e.do(
		t,
		http.MethodGet,
		"/channels/"+channel+"/moderation/comments?cursor=bad!",
		nil,
		e.creator,
	)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)

	code, _ = e.do(t, http.MethodGet, "/channels/"+channel+"/moderation/comments", nil, e.viewer)
	assert.Equal(t, http.StatusForbidden, code)

	// Approve publishes; deciding twice conflicts.
	code, body := e.do(t, http.MethodPost, "/moderation/comments/"+first+"/approve", nil, e.creator)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "published", body["state"])
	code, _ = e.do(t, http.MethodPost, "/moderation/comments/"+first+"/approve", nil, e.creator)
	assert.Equal(t, http.StatusConflict, code)
	code, _ = e.do(t, http.MethodPost, "/moderation/comments/"+second+"/approve", nil, e.viewer)
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = e.do(
		t,
		http.MethodPost,
		"/moderation/comments/"+uuid.NewV7().String()+"/approve",
		nil,
		e.creator,
	)
	assert.Equal(t, http.StatusNotFound, code)

	// Reject with no body at all: the author is not blocked.
	code, body = e.do(t, http.MethodPost, "/moderation/comments/"+second+"/reject", nil, e.creator)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "rejected", body["state"])
	code, settings = e.do(
		t,
		http.MethodGet,
		"/channels/"+channel+"/comment-settings",
		nil,
		e.creator,
	)
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, settings["blockedChannelIds"])

	// Reject with a body that blocks the author.
	code, body = e.do(t, http.MethodPost, "/moderation/comments/"+published+"/reject",
		map[string]any{"blockAuthor": true}, e.creator)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "rejected", body["state"])
	code, settings = e.do(
		t,
		http.MethodGet,
		"/channels/"+channel+"/comment-settings",
		nil,
		e.creator,
	)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, []any{e.viewerChannel.String()}, settings["blockedChannelIds"])

	code, body = e.post(t, e.viewer, "I am blocked now", "")
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, "held", body["state"], "a blocked author is held, not refused")

	// An empty JSON object is also no reason.
	code, _ = e.do(t, http.MethodPost, "/moderation/comments/"+body["id"].(string)+"/reject",
		map[string]any{}, e.creator)
	assert.Equal(t, http.StatusOK, code)
}

func TestCommentSettingsBelongToTheChannelOwner(t *testing.T) {
	e := newEnv(t)
	path := "/channels/" + e.creatorChannel.String() + "/comment-settings"

	code, body := e.do(t, http.MethodGet, path, nil, e.creator)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "open", body["policy"])

	code, _ = e.do(t, http.MethodGet, path, nil, e.viewer)
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = e.do(t, http.MethodPut, path, map[string]any{"policy": "open"}, e.viewer)
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = e.do(
		t,
		http.MethodGet,
		"/channels/"+uuid.NewV7().String()+"/comment-settings",
		nil,
		e.creator,
	)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodPut, path, map[string]any{"policy": "sometimes"}, e.creator)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
	code, _ = e.do(t, http.MethodGet, path, nil, "")
	assert.Equal(t, http.StatusUnauthorized, code)

	e.users.SetErrs(commentstest.Unavailable, nil)
	code, _ = e.do(t, http.MethodGet, path, nil, e.creator)
	assert.Equal(t, http.StatusServiceUnavailable, code)
}

func TestEditDeleteRateAndReport(t *testing.T) {
	e := newEnv(t)
	top := e.mustPost(t, e.viewer, "original", "")

	code, body := e.do(
		t,
		http.MethodPatch,
		"/comments/"+top,
		map[string]any{"text": "edited"},
		e.viewer,
	)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, true, body["edited"])
	assert.Equal(t, "edited", body["text"])
	code, _ = e.do(
		t,
		http.MethodPatch,
		"/comments/"+top,
		map[string]any{"text": "mine now"},
		e.creator,
	)
	assert.Equal(t, http.StatusForbidden, code, "not even the creator edits")
	code, _ = e.do(
		t,
		http.MethodPatch,
		"/comments/"+uuid.NewV7().String(),
		map[string]any{"text": "x"},
		e.viewer,
	)
	assert.Equal(t, http.StatusNotFound, code)

	code, body = e.do(
		t,
		http.MethodPut,
		"/comments/"+top+"/rating",
		map[string]any{"rating": "like"},
		e.nobody,
	)
	require.Equal(t, http.StatusOK, code, body)
	assert.EqualValues(t, 1, body["likes"])
	assert.Equal(t, "like", body["viewerRating"])
	code, body = e.do(t, http.MethodGet, "/comments/"+top, nil, e.nobody)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "like", body["viewerRating"], "the caller's own comment rating")
	code, body = e.do(t, http.MethodDelete, "/comments/"+top+"/rating", nil, e.nobody)
	require.Equal(t, http.StatusOK, code, body)
	assert.EqualValues(t, 0, body["likes"])
	assert.NotContains(t, body, "viewerRating")

	code, _ = e.do(
		t,
		http.MethodPost,
		"/comments/"+top+"/report",
		map[string]any{"reason": "nonsense"},
		e.nobody,
	)
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
	code, _ = e.do(t, http.MethodPost, "/comments/"+uuid.NewV7().String()+"/report",
		map[string]any{"reason": "spam"}, e.nobody)
	assert.Equal(t, http.StatusNotFound, code)

	// The creator may remove someone else's comment; a stranger may not.
	code, _ = e.do(t, http.MethodDelete, "/comments/"+top, nil, e.nobody)
	assert.Equal(t, http.StatusForbidden, code)
	other := e.mustPost(t, e.viewer, "another", "")
	code, _ = e.do(t, http.MethodDelete, "/comments/"+other, nil, e.creator)
	assert.Equal(t, http.StatusNoContent, code)
	code, _ = e.do(t, http.MethodDelete, "/comments/"+top, nil, e.viewer)
	assert.Equal(t, http.StatusNoContent, code)
	code, _ = e.do(t, http.MethodDelete, "/comments/"+top, nil, e.viewer)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodGet, "/comments/"+top, nil, e.viewer)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(
		t,
		http.MethodPut,
		"/comments/"+top+"/rating",
		map[string]any{"rating": "like"},
		e.nobody,
	)
	assert.Equal(t, http.StatusNotFound, code)
	code, body = e.do(t, http.MethodGet, "/comments/"+top+"/replies", nil, "")
	require.Equal(t, http.StatusOK, code, "a deleted comment's replies are still reachable")
	assert.Empty(t, items(body))
	code, _ = e.do(t, http.MethodDelete, "/comments/"+uuid.NewV7().String(), nil, e.viewer)
	assert.Equal(t, http.StatusNotFound, code)
}

func TestCreatorControls(t *testing.T) {
	e := newEnv(t)
	top := e.mustPost(t, e.viewer, "pin me", "")
	reply := e.mustPost(t, e.viewer, "a reply", top)

	code, body := e.do(t, http.MethodPut, "/comments/"+top+"/pin", nil, e.creator)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, true, body["pinned"])
	code, body = e.do(t, http.MethodDelete, "/comments/"+top+"/pin", nil, e.creator)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, body["pinned"])
	code, body = e.do(t, http.MethodPut, "/comments/"+reply+"/heart", nil, e.creator)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, body["hearted"])
	code, body = e.do(t, http.MethodDelete, "/comments/"+reply+"/heart", nil, e.creator)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, body["hearted"])

	code, _ = e.do(t, http.MethodPut, "/comments/"+reply+"/pin", nil, e.creator)
	assert.Equal(t, http.StatusBadRequest, code, "a reply cannot be pinned")
	code, _ = e.do(t, http.MethodPut, "/comments/"+top+"/pin", nil, e.viewer)
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = e.do(t, http.MethodPut, "/comments/"+uuid.NewV7().String()+"/heart", nil, e.creator)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodPut, "/comments/"+top+"/heart", nil, "")
	assert.Equal(t, http.StatusUnauthorized, code)

	code, _ = e.do(t, http.MethodGet, "/comments/"+reply+"/replies", nil, "")
	assert.Equal(t, http.StatusNotFound, code, "replies hang from top-level comments only")
	code, _ = e.do(t, http.MethodGet, "/comments/"+uuid.NewV7().String()+"/replies", nil, "")
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = e.do(t, http.MethodGet, "/comments/"+top+"/replies?cursor=x!", nil, "")
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)
	code, _ = e.do(t, http.MethodGet, "/videos/"+e.videoID+"/comments?cursor=x!", nil, "")
	assert.GreaterOrEqual(t, code, 400)
	assert.Less(t, code, 500)

	// A held comment is not pinnable.
	_, err := e.db.ExecContext(
		t.Context(),
		`update comments.comments set state = 'held' where id = $1`,
		top,
	)
	require.NoError(t, err)
	code, _ = e.do(t, http.MethodPut, "/comments/"+top+"/pin", nil, e.creator)
	assert.Equal(t, http.StatusNotFound, code)
}

func TestStoreFailuresAreInternalErrors(t *testing.T) {
	e := newEnv(t)
	top := e.mustPost(t, e.viewer, "hello", "")
	require.NoError(t, e.db.Close())
	channel := e.creatorChannel.String()

	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/videos/" + e.videoID + "/comments", nil},
		{http.MethodPost, "/videos/" + e.videoID + "/comments", map[string]any{"text": "x"}},
		{http.MethodGet, "/comments/" + top, nil},
		{http.MethodPatch, "/comments/" + top, map[string]any{"text": "x"}},
		{http.MethodDelete, "/comments/" + top, nil},
		{http.MethodGet, "/comments/" + top + "/replies", nil},
		{http.MethodPost, "/comments/" + top + "/replies", map[string]any{"text": "x"}},
		{http.MethodPut, "/comments/" + top + "/rating", map[string]any{"rating": "like"}},
		{http.MethodPost, "/comments/" + top + "/report", map[string]any{"reason": "spam"}},
		{http.MethodPut, "/comments/" + top + "/pin", nil},
		{http.MethodPost, "/moderation/comments/" + top + "/approve", nil},
		{http.MethodGet, "/channels/" + channel + "/comment-settings", nil},
		{http.MethodPut, "/channels/" + channel + "/comment-settings", map[string]any{"policy": "open"}},
		{http.MethodGet, "/channels/" + channel + "/moderation/comments", nil},
	} {
		code, _ := e.do(t, req.method, req.path, req.body, e.creator)
		assert.Equal(t, http.StatusInternalServerError, code, req.method+" "+req.path)
	}
}

// The generated server refuses anonymous calls to these before they reach the
// handler; called directly, the handler still refuses them itself.
func TestHandlersRequireACallerWhenCalledDirectly(t *testing.T) {
	s := api.NewService(nil, nil, nil, nil)
	ctx := t.Context()

	for name, call := range map[string]func() error{
		"CreateComment": func() error { _, err := s.CreateComment(ctx, api.CreateCommentRequest{}); return err },
		"UpdateComment": func() error { _, err := s.UpdateComment(ctx, api.UpdateCommentRequest{}); return err },
		"DeleteComment": func() error { _, err := s.DeleteComment(ctx, api.DeleteCommentRequest{}); return err },
		"CreateReply":   func() error { _, err := s.CreateReply(ctx, api.CreateReplyRequest{}); return err },
		"SetCommentRating": func() error {
			_, err := s.SetCommentRating(ctx, api.SetCommentRatingRequest{})
			return err
		},
		"ReportComment": func() error { _, err := s.ReportComment(ctx, api.ReportCommentRequest{}); return err },
		"PinComment":    func() error { _, err := s.PinComment(ctx, api.PinCommentRequest{}); return err },
		"ApproveComment": func() error {
			_, err := s.ApproveComment(ctx, api.ApproveCommentRequest{})
			return err
		},
		"GetCommentSettings": func() error {
			_, err := s.GetCommentSettings(ctx, api.GetCommentSettingsRequest{})
			return err
		},
		"ListModerationQueue": func() error {
			_, err := s.ListModerationQueue(ctx, api.ListModerationQueueRequest{})
			return err
		},
	} {
		var problem interface{ StatusCode() int }
		require.ErrorAs(t, call(), &problem, name)
		assert.Equal(t, http.StatusUnauthorized, problem.StatusCode(), name)
	}
}
