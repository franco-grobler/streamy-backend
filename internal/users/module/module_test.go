package module

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/users"
	"github.com/franco-grobler/streamy-backend/internal/users/api"
	"github.com/franco-grobler/streamy-backend/internal/users/userstest"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

type env struct {
	db     *pgtest.DB
	module *Module
	auth   *userstest.Auth
	images *blob.Local
	bus    *bus.Memory
	server http.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()

	db := userstest.NewDB(t)
	images, err := blob.NewLocal(t.TempDir(), "http://cdn.test/blob", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = images.Close() })

	memory := bus.NewMemory(bus.MemoryOptions{})
	t.Cleanup(func() { _ = memory.Close(context.Background()) })

	var config users.Config
	config.Cleanup.Interval = 20 * time.Millisecond
	config.Handles.Reserved = []string{"@streamy"}
	config.Handles.ReleaseRetention = time.Hour

	auth := &userstest.Auth{}
	m, err := New(config, platform.Deps{
		DB:   db.DB,
		DSN:  db.DSN,
		Bus:  memory,
		Blob: images,
		Auth: authn.New(userstest.Verifier{}, ""),
	}, Ports{Auth: auth})
	require.NoError(t, err)

	require.NoError(t, m.Subscribe())

	mux := http.NewServeMux()
	m.Register(mux)

	return &env{
		db: db, module: m, auth: auth, images: images, bus: memory,
		server: apierr.Middleware(api.DefaultErrorOptions())(mux),
	}
}

func (e *env) do(t *testing.T, method, path string, body any, token string) (int, map[string]any) {
	t.Helper()

	data, err := json.Marshal(body)
	require.NoError(t, err)
	if body == nil {
		data = nil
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

func TestNewRequiresItsDependencies(t *testing.T) {
	db := pgtest.New(t)
	images, err := blob.NewLocal(t.TempDir(), "http://cdn.test", []byte("s"))
	require.NoError(t, err)
	defer func() { _ = images.Close() }()

	memory := bus.NewMemory(bus.MemoryOptions{})
	defer func() { _ = memory.Close(context.Background()) }()

	full := platform.Deps{
		DB: db.DB, Bus: memory, Blob: images, Auth: authn.New(userstest.Verifier{}, ""),
	}
	ports := Ports{Auth: &userstest.Auth{}}
	without := func(drop func(*platform.Deps)) platform.Deps {
		deps := full
		drop(&deps)
		return deps
	}

	cases := map[string]struct {
		deps  platform.Deps
		ports Ports
	}{
		"database": {deps: without(func(d *platform.Deps) { d.DB = nil }), ports: ports},
		"bus":      {deps: without(func(d *platform.Deps) { d.Bus = nil }), ports: ports},
		"blob":     {deps: without(func(d *platform.Deps) { d.Blob = nil }), ports: ports},
		"authn":    {deps: without(func(d *platform.Deps) { d.Auth = nil }), ports: ports},
		"auth":     {deps: full},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := New(users.Config{}, tc.deps, tc.ports)
			require.ErrorContains(t, err, "required")
		})
	}

	m, err := New(users.Config{}, full, ports)
	require.NoError(t, err)
	assert.Equal(t, "users", m.Name())
	assert.NoError(t, m.Subscribe(), "users consumes streamy.auth.account.deleted")
	assert.Equal(t, "users", Migrations().Schema)
}

// The whole of a user's life through the HTTP API and the port, with events
// relayed onto the in-memory bus as the monolith would.
func TestAccountLifecycle(t *testing.T) {
	e := newEnv(t)

	var (
		mu       sync.Mutex
		received = map[string]int{}
	)
	for _, subject := range []string{
		userscontract.SubjectProfileCreated, userscontract.SubjectProfileDeleted,
		userscontract.SubjectChannelCreated, userscontract.SubjectChannelUpdated,
	} {
		require.NoError(
			t,
			e.bus.Subscribe(subject, "test", func(_ context.Context, msg bus.Message) error {
				mu.Lock()
				defer mu.Unlock()
				received[msg.Subject]++
				return nil
			}),
		)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.module.Run(ctx) }()

	// Register.
	code, profile := e.do(t, http.MethodPost, "/users", map[string]any{
		"username":    "ada",
		"password":    "a long enough password",
		"displayName": "Ada",
		"country":     "GB",
	}, "")
	require.Equal(t, http.StatusCreated, code, profile)
	token := profile["id"].(string)
	assert.Equal(t, e.auth.Created["ada"], token)

	code, _ = e.do(t, http.MethodGet, "/users/me/channel", nil, token)
	require.Equal(t, http.StatusNotFound, code, "no channel yet")

	// Create a channel and brand it.
	code, channel := e.do(
		t,
		http.MethodPost,
		"/channels",
		map[string]any{"handle": "@Ada", "title": "Ada"},
		token,
	)
	require.Equal(t, http.StatusCreated, code, channel)
	channelID := channel["id"].(string)

	code, own := e.do(t, http.MethodGet, "/users/me/channel", nil, token)
	require.Equal(t, http.StatusOK, code, own)
	assert.Equal(t, channelID, own["id"])
	assert.Equal(t, "@Ada", own["handle"])

	for _, kind := range []string{"avatar", "banner"} {
		_, err := e.images.Put(t.Context(), blob.Keys.ChannelImage(channelID, kind),
			strings.NewReader("jpeg"), blob.PutOptions{ContentType: "image/jpeg", Size: 4})
		require.NoError(t, err)
	}
	code, branded := e.do(t, http.MethodPut, "/channels/"+channelID+"/branding", map[string]any{
		"avatarKey": blob.Keys.ChannelImage(channelID, "avatar"),
		"bannerKey": blob.Keys.ChannelImage(channelID, "banner"),
	}, token)
	require.Equal(t, http.StatusOK, code, branded)
	assert.Contains(
		t,
		branded["avatarUrl"],
		"http://cdn.test/blob/images/channels/"+channelID+"/avatar.jpg?v=",
	)

	code, byHandle := e.do(t, http.MethodGet, "/handles/@ada", nil, "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, channelID, byHandle["id"])

	code, availability := e.do(t, http.MethodGet, "/handles/@ADA/available", nil, token)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "taken", availability["reason"])

	// Other modules see it through the port.
	port := e.module.Port()
	hydrated, err := port.GetChannels(t.Context(), &userscontract.GetChannelsRequest{
		ChannelIds: []string{channelID, channelID, uuid.NewV7().String()},
	})
	require.NoError(t, err)
	require.Len(t, hydrated.GetChannels(), 1, "duplicates collapse and misses are absent")
	got := hydrated.GetChannels()[channelID]
	assert.Equal(t, token, got.GetUserId())
	assert.Equal(t, "@Ada", got.GetHandle())
	assert.Equal(t, "GB", got.GetCountry())
	assert.Equal(t, branded["avatarUrl"], got.GetAvatarUrl())

	forUser, err := port.GetChannelForUser(
		t.Context(),
		&userscontract.GetChannelForUserRequest{UserId: token},
	)
	require.NoError(t, err)
	assert.Equal(t, channelID, forUser.GetChannel().GetId())

	// The account can no longer be deleted here, where no password is checked.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/users/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	e.server.ServeHTTP(rec, req)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)

	// Its holder deletes it in auth, which publishes the event users erases
	// the account on, and then users removes the credential through auth.
	require.NoError(t, e.bus.Publish(t.Context(), authcontract.SubjectAccountDeleted,
		&authcontract.AuthAccountDeleted{UserId: token, OccurredAt: timestamppb.Now()}))
	// The sweep, on its 20ms interval here, may remove it too: both calls
	// are DeleteCredential, which converges.
	require.Eventually(t, func() bool {
		return slices.Contains(e.auth.DeletedIDs(), token)
	}, 10*time.Second, 20*time.Millisecond, "the credential is removed once the profile is gone")

	code, _ = e.do(t, http.MethodGet, "/users/me", nil, token)
	require.Equal(t, http.StatusNotFound, code, "the profile is gone")

	// Objects go after the rows, so this is polled.
	require.Eventually(t, func() bool {
		_, _, err := e.images.Get(t.Context(), blob.Keys.ChannelImage(channelID, "avatar"))
		return errors.Is(err, blob.ErrNotFound)
	}, 10*time.Second, 20*time.Millisecond, "branding goes with the channel")

	gone, err := port.GetChannelByHandle(
		t.Context(),
		&userscontract.GetChannelByHandleRequest{Handle: "ada"},
	)
	require.NoError(t, err, "a miss is an answer, not an error")
	assert.Nil(t, gone.GetChannel())

	code, _ = e.do(t, http.MethodGet, "/handles/@ada/available", nil, uuid.NewV7().String())
	require.Equal(t, http.StatusOK, code)

	// Every event reached the bus through the relay.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return received[userscontract.SubjectProfileCreated] == 1 &&
			received[userscontract.SubjectChannelCreated] == 1 &&
			received[userscontract.SubjectChannelUpdated] == 1 &&
			received[userscontract.SubjectProfileDeleted] == 1
	}, 10*time.Second, 20*time.Millisecond, "events relayed: %v", received)

	// The bus delivers before the relay's delete commits, so this is polled.
	require.Eventually(t, func() bool {
		var left int
		require.NoError(
			t,
			e.db.QueryRowContext(t.Context(), `select count(*) from users.outbox`).Scan(&left),
		)
		return left == 0
	}, 10*time.Second, 20*time.Millisecond, "the relay drained the outbox")

	cancel()
	require.NoError(t, <-done)
}

func TestPortAnswersViewerPreferences(t *testing.T) {
	e := newEnv(t)

	register := func(name string) string {
		t.Helper()
		code, profile := e.do(t, http.MethodPost, "/users", map[string]any{
			"username": name, "password": "a long enough password", "displayName": name,
		}, "")
		require.Equal(t, http.StatusCreated, code, profile)
		return profile["id"].(string)
	}
	restricted, unsaved := register("ada"), register("bob")

	code, saved := e.do(t, http.MethodPut, "/users/me/preferences", map[string]any{
		"language": "en", "region": "GB", "restrictedMode": true, "autoplay": true,
	}, restricted)
	require.Equal(t, http.StatusOK, code, saved)

	ask := func() map[string]*userscontract.ViewerPreferences {
		t.Helper()
		res, err := e.module.Port().GetViewerPreferences(
			t.Context(),
			&userscontract.GetViewerPreferencesRequest{
				ViewerIds: []string{restricted, unsaved, restricted, uuid.NewV7().String()},
			},
		)
		require.NoError(t, err)
		return res.GetPreferences()
	}

	got := ask()
	require.Len(t, got, 2, "duplicates collapse and a viewer with no profile is absent")
	assert.True(t, got[restricted].GetRestrictedMode())

	// A viewer who never saved preferences is answered with the defaults they
	// see in their own settings.
	code, own := e.do(t, http.MethodGet, "/users/me/preferences", nil, unsaved)
	require.Equal(t, http.StatusOK, code, own)
	assert.Equal(t, own["restrictedMode"], got[unsaved].GetRestrictedMode())
	assert.False(t, got[unsaved].GetRestrictedMode())

	// With restricted mode on by default, it is on for them too, and a saved
	// choice still wins.
	e.module.defaults.RestrictedMode = true
	got = ask()
	assert.True(t, got[unsaved].GetRestrictedMode())
	assert.True(t, got[restricted].GetRestrictedMode())
}

func TestRunSweepsQueuedCleanups(t *testing.T) {
	e := newEnv(t)
	id := uuid.NewV7().String()
	e.db.MustExec(t, `insert into users.credential_cleanups (auth_id, reason, not_before)
		values ('`+id+`', 'deletion', now())`)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.module.Run(ctx) }()

	require.Eventually(t, func() bool { return len(e.auth.DeletedIDs()) == 1 },
		10*time.Second, 20*time.Millisecond)
	assert.Equal(t, []string{id}, e.auth.DeletedIDs())

	cancel()
	require.NoError(t, <-done)
}

func TestRunLogsAFailingSweep(t *testing.T) {
	e := newEnv(t)
	// The sweep fails on every tick; Run keeps going until it is stopped.
	e.db.MustExec(t, `alter table users.credential_cleanups rename to gone`)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	require.NoError(t, e.module.Run(ctx))
}

func TestRunWithTheDefaultInterval(t *testing.T) {
	e := newEnv(t)
	e.module.config.Cleanup.Interval = 0

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	require.NoError(t, e.module.Run(ctx))
}

func TestPortRefusesMalformedRequests(t *testing.T) {
	port := newEnv(t).module.Port()

	_, err := port.GetChannels(
		t.Context(),
		&userscontract.GetChannelsRequest{ChannelIds: []string{"nope"}},
	)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = port.GetChannelByHandle(
		t.Context(),
		&userscontract.GetChannelByHandleRequest{Handle: " "},
	)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = port.GetChannelForUser(
		t.Context(),
		&userscontract.GetChannelForUserRequest{UserId: "nope"},
	)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	empty, err := port.GetChannels(t.Context(), &userscontract.GetChannelsRequest{})
	require.NoError(t, err)
	assert.Empty(t, empty.GetChannels())

	none, err := port.GetChannelForUser(
		t.Context(),
		&userscontract.GetChannelForUserRequest{UserId: uuid.NewV7().String()},
	)
	require.NoError(t, err)
	assert.Nil(t, none.GetChannel(), "a user without a channel is an answer")

	_, err = port.GetViewerPreferences(
		t.Context(),
		&userscontract.GetViewerPreferencesRequest{ViewerIds: []string{"nope"}},
	)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	nobody, err := port.GetViewerPreferences(
		t.Context(),
		&userscontract.GetViewerPreferencesRequest{},
	)
	require.NoError(t, err)
	assert.Empty(t, nobody.GetPreferences())
}

func TestPortReportsDatabaseFailuresAsInternal(t *testing.T) {
	e := newEnv(t)
	port := e.module.Port()
	require.NoError(t, e.db.Close())

	_, err := port.GetChannels(
		t.Context(),
		&userscontract.GetChannelsRequest{ChannelIds: []string{uuid.NewV7().String()}},
	)
	assert.Equal(t, codes.Internal, status.Code(err))

	_, err = port.GetChannelByHandle(
		t.Context(),
		&userscontract.GetChannelByHandleRequest{Handle: "@ada"},
	)
	assert.Equal(t, codes.Internal, status.Code(err))

	_, err = port.GetChannelForUser(
		t.Context(),
		&userscontract.GetChannelForUserRequest{UserId: uuid.NewV7().String()},
	)
	assert.Equal(t, codes.Internal, status.Code(err))

	_, err = port.GetViewerPreferences(
		t.Context(),
		&userscontract.GetViewerPreferencesRequest{ViewerIds: []string{uuid.NewV7().String()}},
	)
	assert.Equal(t, codes.Internal, status.Code(err))
}
