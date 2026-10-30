package module

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/search"
	"github.com/franco-grobler/streamy-backend/internal/search/api"
	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/internal/search/searchtest"
	"github.com/franco-grobler/streamy-backend/internal/search/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	searchcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/search"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

type fixture struct {
	env    *searchtest.Env
	bus    *bus.Memory
	module *Module
}

func ports(e *searchtest.Env) Ports {
	return Ports{
		Users: e.Users, Video: e.Video, Playlists: e.Playlists,
		Engagement: e.Engagement, Recommendations: e.Recommendations,
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	e := searchtest.New(t)
	b := bus.NewMemory(bus.MemoryOptions{Workers: 2})
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	m, err := New(searchtest.TestConfig(), platform.Deps{
		DB:     e.DB.DB,
		DSN:    e.DB.DSN,
		Bus:    b,
		Auth:   authn.New(searchtest.NewTokens(), ""),
		Logger: slog.Default(),
	}, ports(e))
	require.NoError(t, err)

	return &fixture{env: e, bus: b, module: m}
}

func TestNewRequiresDependencies(t *testing.T) {
	_, err := New(search.Config{}, platform.Deps{}, Ports{})
	assert.Error(t, err)
}

func TestNewRequiresPorts(t *testing.T) {
	f := newFixture(t)
	deps := f.module.deps
	deps.Logger = nil
	_, err := New(search.Config{}, deps, Ports{})
	assert.Error(t, err)
}

func TestMigrationsAreIdempotent(t *testing.T) {
	f := newFixture(t)
	assert.Equal(t, "search", Migrations().Schema)

	applied, err := migrate.Apply(t.Context(), f.env.DB.DB, Migrations())
	require.NoError(t, err)
	assert.Empty(t, applied, "searchtest already applied them")
	assert.Equal(t, "search", f.module.Name())
}

func TestRegisterMountsTheAPI(t *testing.T) {
	f := newFixture(t)
	mux := http.NewServeMux()
	f.module.Register(mux)
	server := httptest.NewServer(apierr.Middleware(api.DefaultErrorOptions())(mux))
	t.Cleanup(server.Close)

	res, err := http.Get(server.URL + "/search?q=anything")
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)

	req, err := http.NewRequest(http.MethodPost, server.URL+"/search/reindex", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer forged")
	res, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "tokens go through deps.Auth")
}

func TestQueryPort(t *testing.T) {
	f := newFixture(t)
	e := f.env
	owner := uuid.NewV7()
	channel := e.CreateChannel(t, owner, "@moths", "Moths")
	var videos []string
	for range 3 {
		videos = append(videos, e.PublishVideo(t, channel, "Moths at night", "").String())
	}
	e.CreatePlaylist(t, owner, channel, "Moths")

	p := f.module.Port()
	res, err := p.Query(t.Context(), &searchcontract.QueryRequest{
		Text:  "moths",
		Types: []searchcontract.EntityType{searchcontract.EntityType_ENTITY_TYPE_VIDEO},
		Limit: 2,
	})
	require.NoError(t, err)
	require.Len(t, res.GetHits(), 2)
	for _, h := range res.GetHits() {
		assert.Equal(t, searchcontract.EntityType_ENTITY_TYPE_VIDEO, h.GetType())
		assert.Contains(t, videos, h.GetId())
		assert.Positive(t, h.GetScore())
	}
	require.NotEmpty(t, res.GetNextCursor())

	next, err := p.Query(t.Context(), &searchcontract.QueryRequest{
		Text:   "moths",
		Types:  []searchcontract.EntityType{searchcontract.EntityType_ENTITY_TYPE_VIDEO},
		Cursor: res.GetNextCursor(),
		Limit:  2,
	})
	require.NoError(t, err)
	assert.Len(t, next.GetHits(), 1)
	assert.Empty(t, next.GetNextCursor())

	all, err := p.Query(t.Context(), &searchcontract.QueryRequest{Text: "moths"})
	require.NoError(t, err)
	assert.Len(t, all.GetHits(), 5, "every type when none is named")

	_, err = p.Query(t.Context(), &searchcontract.QueryRequest{Text: "moths", Cursor: "junk"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = p.Query(t.Context(), &searchcontract.QueryRequest{
		Text:  "moths",
		Types: []searchcontract.EntityType{searchcontract.EntityType_ENTITY_TYPE_UNSPECIFIED},
	})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = p.Query(t.Context(), &searchcontract.QueryRequest{
		Text:   "moths",
		Cursor: services.EncodeCursor(&models.Cursor{Key: "NaN", ID: uuid.NewV7().String()}),
	})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

type failingReader struct{}

func (failingReader) QueryHits(context.Context, models.Query) (*models.HitPage, error) {
	return nil, errors.New("database down")
}

func TestPortFailuresAreStatusErrors(t *testing.T) {
	_, err := port{
		service: failingReader{},
	}.Query(
		t.Context(),
		&searchcontract.QueryRequest{Text: "x"},
	)
	assert.Equal(t, codes.Internal, status.Code(err))
}

// Subscribe and Run together: other modules' events published on the bus
// build the index, and the worker runs a queued rebuild.
func TestSubscribeAndRun(t *testing.T) {
	f := newFixture(t)
	e := f.env
	require.NoError(t, f.module.Subscribe())

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.module.Run(ctx) }()

	findable := func(id uuid.UUID) func() bool {
		return func() bool { return e.Indexed(t, id) }
	}

	owner, channel, video, playlist := uuid.NewV7(), uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	e.Users.Put(&userscontract.Channel{Id: channel.String(), UserId: owner.String(), Title: "Bees"})
	require.NoError(t, f.bus.Publish(ctx, userscontract.SubjectChannelCreated,
		&userscontract.UsersChannelCreated{ChannelId: channel.String()}))
	require.Eventually(t, findable(channel), 5*time.Second, 20*time.Millisecond)

	e.Video.Put(&videocontract.Video{
		Id: video.String(), ChannelId: channel.String(), Title: "Bees dancing",
		Status:      videocontract.Status_STATUS_PUBLISHED,
		Visibility:  videocontract.Visibility_VISIBILITY_PUBLIC,
		PublishedAt: timestamppb.Now(),
	})
	require.NoError(t, f.bus.Publish(ctx, videocontract.SubjectPublished,
		&videocontract.VideoPublished{VideoId: video.String()}))
	require.Eventually(t, findable(video), 5*time.Second, 20*time.Millisecond)

	e.Playlists.Put(&playlistscontract.Playlist{
		Id: playlist.String(), Title: "Bees", Kind: playlistscontract.Kind_KIND_USER,
		Visibility: playlistscontract.Visibility_VISIBILITY_PUBLIC,
	})
	require.NoError(t, f.bus.Publish(ctx, playlistscontract.SubjectPlaylistChanged,
		&playlistscontract.PlaylistsPlaylistChanged{
			PlaylistId: playlist.String(),
			Visibility: playlistscontract.Visibility_VISIBILITY_PUBLIC,
		}))
	require.Eventually(t, findable(playlist), 5*time.Second, 20*time.Millisecond)

	v := e.Video.Get(video.String())
	v.Title = "Bees waggling"
	e.Video.Put(v)
	require.NoError(t, f.bus.Publish(ctx, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
		VideoId:       video.String(),
		ChangedFields: []videocontract.VideoField{videocontract.VideoField_VIDEO_FIELD_TITLE},
	}))
	require.Eventually(t, func() bool {
		d, err := e.Service.GetDocument(ctx, video)
		return err == nil && d.Title == "Bees waggling"
	}, 5*time.Second, 20*time.Millisecond)

	require.NoError(t, f.bus.Publish(ctx, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
		}))
	require.Eventually(
		t,
		func() bool { return !e.Indexed(t, video) },
		5*time.Second,
		20*time.Millisecond,
	)

	require.NoError(t, f.bus.Publish(ctx, userscontract.SubjectChannelUpdated,
		&userscontract.UsersChannelUpdated{
			ChannelId: channel.String(),
			ChangedFields: []userscontract.ChannelField{
				userscontract.ChannelField_CHANNEL_FIELD_TITLE,
			},
		}))

	job, err := e.Service.Reindex(ctx, nil, nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return e.Count(t, `select count(*) from search.reindex_jobs
			where id = $1 and state = 'completed'`, job.ID.String()) == 1
	}, 10*time.Second, 50*time.Millisecond)

	require.NoError(t, f.bus.Publish(
		ctx,
		userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{
			UserId:     owner.String(),
			ChannelIds: []string{channel.String()},
		},
	))
	require.Eventually(
		t,
		func() bool { return !e.Indexed(t, channel) },
		5*time.Second,
		20*time.Millisecond,
	)

	require.NoError(t, f.bus.Publish(ctx, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: video.String()}))
	require.Eventually(t, func() bool {
		return e.Count(
			t,
			`select count(*) from search.index_state where entity_id = $1 and deleted`,
			video.String(),
		) == 1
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
