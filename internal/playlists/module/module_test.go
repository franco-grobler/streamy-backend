package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/playlists"
	"github.com/franco-grobler/streamy-backend/internal/playlists/api"
	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/internal/playlists/playliststest"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

type fixture struct {
	env    *playliststest.Env
	bus    *bus.Memory
	module *Module
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	e := playliststest.New(t)
	b := bus.NewMemory(bus.MemoryOptions{Workers: 2})
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	m, err := New(playlists.Config{}, platform.Deps{
		DB:     e.DB.DB,
		DSN:    e.DB.DSN,
		Bus:    b,
		Auth:   authn.New(playliststest.NewTokens(), ""),
		Logger: slog.Default(),
	}, Ports{Users: e.Users, Video: e.Video})
	require.NoError(t, err)

	return &fixture{env: e, bus: b, module: m}
}

func TestNewRequiresDependencies(t *testing.T) {
	_, err := New(playlists.Config{}, platform.Deps{}, Ports{})
	assert.Error(t, err)
}

func TestNewRequiresPorts(t *testing.T) {
	f := newFixture(t)
	deps := f.module.deps
	deps.Logger = nil
	_, err := New(playlists.Config{}, deps, Ports{})
	assert.Error(t, err)
}

func TestMigrationsAreIdempotent(t *testing.T) {
	f := newFixture(t)
	assert.Equal(
		t,
		"playlist",
		Migrations().Schema,
		"the catalogue names the schema in the singular",
	)

	applied, err := migrate.Apply(t.Context(), f.env.DB.DB, Migrations())
	require.NoError(t, err)
	assert.Empty(t, applied, "playliststest already applied them")
	assert.Equal(t, "playlists", f.module.Name())
}

func TestRegisterMountsTheAPI(t *testing.T) {
	f := newFixture(t)
	mux := http.NewServeMux()
	f.module.Register(mux)
	server := httptest.NewServer(apierr.Middleware(api.DefaultErrorOptions())(mux))
	t.Cleanup(server.Close)

	res, err := http.Get(server.URL + "/playlists/" + uuid.NewV7().String())
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusNotFound, res.StatusCode)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/users/me/liked", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer forged")
	res, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "tokens go through deps.Auth")
}

func TestGetPlaylists(t *testing.T) {
	f := newFixture(t)
	e := f.env
	owner := uuid.NewV7()
	channel := e.Users.Give(owner)

	public, err := e.Service.CreatePlaylist(t.Context(), owner,
		models.NewPlaylist{Title: "Public", Description: "d", Visibility: models.VisibilityPublic})
	require.NoError(t, err)
	video := e.Video.Publish(owner)
	_, err = e.Service.AddItem(t.Context(), public.ID, owner, video)
	require.NoError(t, err)
	private, err := e.Service.CreatePlaylist(t.Context(), owner,
		models.NewPlaylist{Title: "Private"})
	require.NoError(t, err)

	res, err := f.module.Port().GetPlaylists(t.Context(), &playlistscontract.GetPlaylistsRequest{
		PlaylistIds: []string{
			public.ID.String(), private.ID.String(), public.ID.String(),
			uuid.NewV7().String(), "junk",
		},
	})
	require.NoError(t, err)
	require.Len(
		t,
		res.GetPlaylists(),
		2,
		"duplicates collapse; unknown and malformed ids are absent",
	)

	got := res.GetPlaylists()[public.ID.String()]
	assert.Equal(t, owner.String(), got.GetOwnerId())
	assert.Equal(t, channel.String(), got.GetChannelId())
	assert.Equal(t, "Public", got.GetTitle())
	assert.Equal(t, "d", got.GetDescription())
	assert.Equal(t, playlistscontract.Kind_KIND_USER, got.GetKind())
	assert.Equal(t, playlistscontract.Visibility_VISIBILITY_PUBLIC, got.GetVisibility())
	assert.Equal(t, int64(1), got.GetItemCount())
	assert.Equal(t, "https://img.test/"+video.String()+".jpg", got.GetThumbnailUrl())
	assert.NotNil(t, got.GetUpdatedAt())

	p := res.GetPlaylists()[private.ID.String()]
	assert.Equal(t, playlistscontract.Visibility_VISIBILITY_PRIVATE, p.GetVisibility(),
		"a private playlist is returned with its visibility")
	assert.Empty(t, p.GetChannelId(), "and is attributed to no channel")

	empty, err := f.module.Port().
		GetPlaylists(t.Context(), &playlistscontract.GetPlaylistsRequest{})
	require.NoError(t, err)
	assert.Empty(t, empty.GetPlaylists())
}

type failingReader struct{}

func (failingReader) GetPlaylistsByID(context.Context, []uuid.UUID) ([]*models.Playlist, error) {
	return nil, errors.New("database down")
}

func TestPortFailuresAreStatusErrors(t *testing.T) {
	_, err := port{service: failingReader{}}.GetPlaylists(t.Context(),
		&playlistscontract.GetPlaylistsRequest{PlaylistIds: []string{uuid.NewV7().String()}})
	assert.Equal(t, codes.Internal, status.Code(err))
}

type collector struct {
	mu   sync.Mutex
	seen []*playlistscontract.PlaylistsPlaylistChanged
}

func (c *collector) handle(
	_ context.Context,
	_ bus.Message,
	p *playlistscontract.PlaylistsPlaylistChanged,
) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = append(c.seen, p)
	return nil
}

func (c *collector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.seen)
}

// Subscribe and Run together: events from other modules arrive over the
// bus and drive the projections, and the relay forwards the module's own.
func TestSubscribeAndRun(t *testing.T) {
	f := newFixture(t)
	e := f.env
	got := &collector{}
	require.NoError(t, f.bus.Subscribe(playlistscontract.SubjectPlaylistChanged, "test",
		bus.On(got.handle)))
	require.NoError(t, f.module.Subscribe())

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.module.Run(ctx) }()

	owner := uuid.NewV7()
	p, err := e.Service.CreatePlaylist(ctx, owner,
		models.NewPlaylist{Title: "x", Visibility: models.VisibilityPublic})
	require.NoError(t, err)
	require.Eventually(
		t,
		func() bool { return got.count() == 1 },
		5*time.Second,
		20*time.Millisecond,
	)

	video := e.Video.Publish(owner)
	_, err = e.Service.AddItem(ctx, p.ID, owner, video)
	require.NoError(t, err)

	// A like reaches Liked Videos.
	require.NoError(t, f.bus.Publish(ctx, engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{
			ViewerId: owner.String(), VideoId: video.String(),
			Current: engagementcontract.Rating_RATING_LIKE,
		}))
	require.Eventually(t, func() bool {
		return e.Count(t, `select count(*) from playlist.items i
			join playlist.playlists p on p.id = i.playlist_id where p.kind = 'liked'`) == 1
	}, 5*time.Second, 20*time.Millisecond)

	// Hiding and deleting the video mark it.
	require.NoError(t, f.bus.Publish(ctx, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
		}))
	require.Eventually(t, func() bool {
		return e.Count(t, `select count(*) from playlist.video_states where state = 'private'`) == 1
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, f.bus.Publish(ctx, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: video.String()}))
	require.Eventually(t, func() bool {
		return e.Count(t, `select count(*) from playlist.video_states where state = 'deleted'`) == 1
	}, 5*time.Second, 20*time.Millisecond)

	// Deleting the profile takes the playlists, and announces it.
	require.NoError(t, f.bus.Publish(ctx, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: owner.String()}))
	require.Eventually(t, func() bool {
		return e.Count(t, `select count(*) from playlist.playlists`) == 0 && got.count() == 2
	}, 5*time.Second, 20*time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

type failingBus struct{ bus.Bus }

func (failingBus) Subscribe(string, string, bus.Handler) error { return errors.New("no bus") }

func TestSubscribeFailure(t *testing.T) {
	f := newFixture(t)
	f.module.deps.Bus = failingBus{}
	assert.Error(t, f.module.Subscribe())
}
