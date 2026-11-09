package module

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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

	"github.com/franco-grobler/streamy-backend/internal/video"
	"github.com/franco-grobler/streamy-backend/internal/video/api"
	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/videotest"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// music is a category the seed migration creates.
var music = uuid.MustParse("01928000-0000-7000-8000-000000000003")

func stringsReader(s string) *strings.Reader { return strings.NewReader(s) }

func blobOpts() blob.PutOptions { return blob.PutOptions{} }

type noTokens struct{}

func (noTokens) VerifyToken(
	string,
) (*jwt.Claims, error) {
	return nil, errors.New("no tokens here")
}

type fixture struct {
	env    *videotest.Env
	bus    *bus.Memory
	module *Module
}

func newFixture(t *testing.T, config video.Config) *fixture {
	t.Helper()

	e := videotest.New(t)
	b := bus.NewMemory(bus.MemoryOptions{Workers: 2})
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	m, err := New(config, platform.Deps{
		DB:   e.DB.DB,
		DSN:  e.DB.DSN,
		Bus:  b,
		Blob: e.Store,
		Auth: authn.New(noTokens{}, ""),
	}, Ports{Users: e.Users, Transcode: e.Transcode})
	require.NoError(t, err)

	return &fixture{env: e, bus: b, module: m}
}

func TestNewRequiresDependencies(t *testing.T) {
	_, err := New(video.Config{}, platform.Deps{}, Ports{})
	assert.Error(t, err)
}

func TestNewRequiresPorts(t *testing.T) {
	f := newFixture(t, video.Config{})
	deps := f.module.deps
	_, err := New(video.Config{}, deps, Ports{})
	assert.Error(t, err)
}

func TestMigrationsAreIdempotent(t *testing.T) {
	f := newFixture(t, video.Config{})
	assert.Equal(t, "video", Migrations().Schema)

	applied, err := migrate.Apply(t.Context(), f.env.DB.DB, Migrations())
	require.NoError(t, err)
	assert.Empty(t, applied, "videotest already applied them")
	assert.Equal(t, "video", f.module.Name())
}

func TestRegisterMountsTheAPI(t *testing.T) {
	f := newFixture(t, video.Config{})
	mux := http.NewServeMux()
	f.module.Register(mux)
	// The binary installs the error middleware around the mux, as here.
	server := httptest.NewServer(apierr.Middleware(api.DefaultErrorOptions())(mux))
	t.Cleanup(server.Close)

	res, err := http.Get(server.URL + "/categories")
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)

	req, err := http.NewRequest(http.MethodPost, server.URL+"/videos", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer forged")
	res, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "tokens go through deps.Auth")
}

func TestGetVideos(t *testing.T) {
	f := newFixture(t, video.Config{})
	e := f.env
	_, published := e.Published(t)
	_, draft, _ := e.Draft(t, 4)
	_, err := e.Store.Put(t.Context(), "images/videos/"+published.ID.String()+"/thumbnails/0.jpg",
		stringsReader("x"), blobOpts())
	require.NoError(t, err)
	_, err = e.Service.ListThumbnails(t.Context(), published.ID)
	require.NoError(t, err)
	_, err = e.Service.UpdateVideo(t.Context(), published.ID, models.VideoPatch{CategoryID: &music})
	require.NoError(t, err)

	missing := uuid.NewV7().String()
	res, err := f.module.Port().GetVideos(t.Context(), &videocontract.GetVideosRequest{
		VideoIds: []string{
			published.ID.String(),
			draft.ID.String(),
			published.ID.String(),
			missing,
			"junk",
		},
	})
	require.NoError(t, err)

	require.Len(t, res.GetVideos(), 2, "duplicates collapse; unknown and malformed ids are absent")
	got := res.GetVideos()[published.ID.String()]
	assert.Equal(t, published.ChannelID.String(), got.GetChannelId())
	assert.Equal(t, videocontract.Status_STATUS_PUBLISHED, got.GetStatus())
	assert.Equal(t, videocontract.Visibility_VISIBILITY_PUBLIC, got.GetVisibility())
	assert.Equal(t, int32(42), got.GetDurationSeconds())
	assert.Equal(t, music.String(), got.GetCategoryId())
	assert.NotNil(t, got.GetPublishedAt())
	assert.Equal(t, e.Store.PublicURL("images/videos/"+published.ID.String()+"/thumbnails/0.jpg"),
		got.GetThumbnailUrl())

	d := res.GetVideos()[draft.ID.String()]
	assert.Equal(t, videocontract.Status_STATUS_UPLOADING, d.GetStatus(),
		"presence says nothing about visibility")
	assert.Nil(t, d.GetPublishedAt())
	assert.Empty(t, d.GetCategoryId())

	empty, err := f.module.Port().GetVideos(t.Context(), &videocontract.GetVideosRequest{})
	require.NoError(t, err)
	assert.Empty(t, empty.GetVideos())
}

func TestIsVisibleTo(t *testing.T) {
	f := newFixture(t, video.Config{})
	e := f.env
	owner, public := e.Published(t)
	_, unlisted := e.Published(t)
	_, err := e.Service.SetVisibility(t.Context(), unlisted.ID, models.VisibilityUnlisted)
	require.NoError(t, err)
	_, private := e.Published(t)
	_, err = e.Service.SetVisibility(t.Context(), private.ID, models.VisibilityPrivate)
	require.NoError(t, err)
	_, err = e.DB.Exec(`update video.videos set owner_id = $2 where id = $1`,
		private.ID.String(), owner.String())
	require.NoError(t, err)
	_, ready := e.Ready(t)

	ids := []string{
		public.ID.String(), unlisted.ID.String(), private.ID.String(), ready.ID.String(),
		uuid.NewV7().String(),
	}

	anonymous, err := f.module.Port().
		IsVisibleTo(t.Context(), &videocontract.IsVisibleToRequest{VideoIds: ids})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		public.ID.String():   true,
		unlisted.ID.String(): true,
		private.ID.String():  false,
		ready.ID.String():    false,
	}, anonymous.GetVisible(), "an unknown video is absent, which means not visible")

	asOwner, err := f.module.Port().IsVisibleTo(t.Context(), &videocontract.IsVisibleToRequest{
		ViewerId: owner.String(), VideoIds: ids,
	})
	require.NoError(t, err)
	assert.True(
		t,
		asOwner.GetVisible()[private.ID.String()],
		"an owner sees their own private video",
	)
	assert.False(
		t,
		asOwner.GetVisible()[ready.ID.String()],
		"but not someone else's unpublished one",
	)

	_, err = f.module.Port().
		IsVisibleTo(t.Context(), &videocontract.IsVisibleToRequest{ViewerId: "junk"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestIsVisibleToAppliesRestrictedMode(t *testing.T) {
	f := newFixture(t, video.Config{})
	e := f.env
	owner, flagged := e.Published(t)
	_, err := e.Service.UpdateVideo(t.Context(), flagged.ID,
		models.VideoPatch{AgeRestricted: ptr(true)})
	require.NoError(t, err)
	_, plain := e.Published(t)
	_, hidden := e.Published(t)
	_, err = e.Service.UpdateVideo(t.Context(), hidden.ID,
		models.VideoPatch{AgeRestricted: ptr(true)})
	require.NoError(t, err)
	_, err = e.Service.SetVisibility(t.Context(), hidden.ID, models.VisibilityPrivate)
	require.NoError(t, err)

	restricted, open := uuid.NewV7(), uuid.NewV7()
	e.Users.Restrict(restricted)
	e.Users.Restrict(owner)
	ids := []string{flagged.ID.String(), plain.ID.String(), hidden.ID.String()}
	ask := func(viewer string, videos ...string) map[string]bool {
		t.Helper()
		res, err := f.module.Port().IsVisibleTo(t.Context(),
			&videocontract.IsVisibleToRequest{ViewerId: viewer, VideoIds: videos})
		require.NoError(t, err)
		return res.GetVisible()
	}

	assert.Equal(t, map[string]bool{
		flagged.ID.String(): false, plain.ID.String(): true, hidden.ID.String(): false,
	}, ask(restricted.String(), ids...))
	assert.Equal(t, 1, e.Users.PrefsCalls(), "one users call for the whole batch")

	assert.True(t, ask(open.String(), ids...)[flagged.ID.String()])
	assert.True(t, ask("", ids...)[flagged.ID.String()], "anonymous viewers are not filtered")
	assert.Equal(t, 2, e.Users.PrefsCalls(), "and users is not asked about them")

	assert.True(t, ask(owner.String(), ids...)[flagged.ID.String()],
		"an owner sees their own video in restricted mode")
	ask(restricted.String(), plain.ID.String(), hidden.ID.String())
	assert.Equal(t, 2, e.Users.PrefsCalls(),
		"nothing age-restricted and visible in the batch, so nothing to ask")

	e.Users.PrefsErr = status.Error(codes.Unavailable, "down")
	assert.False(t, ask(open.String(), ids...)[flagged.ID.String()], "fails safe")

	res, err := f.module.Port().GetVideos(t.Context(),
		&videocontract.GetVideosRequest{VideoIds: ids})
	require.NoError(t, err)
	assert.True(t, res.GetVideos()[flagged.ID.String()].GetAgeRestricted())
	assert.False(t, res.GetVideos()[plain.ID.String()].GetAgeRestricted())
}

func ptr[T any](v T) *T { return &v }

type failingReader struct{}

func (failingReader) GetVideosByID(context.Context, []uuid.UUID) ([]*models.Video, error) {
	return nil, errors.New("database down")
}
func (failingReader) RecordHydration(context.Context, int)           {}
func (failingReader) RestrictedMode(context.Context, uuid.UUID) bool { return true }

func TestPortFailuresAreStatusErrors(t *testing.T) {
	p := port{service: failingReader{}}

	_, err := p.GetVideos(
		t.Context(),
		&videocontract.GetVideosRequest{VideoIds: []string{uuid.NewV7().String()}},
	)
	assert.Equal(t, codes.Internal, status.Code(err))
	_, err = p.IsVisibleTo(
		t.Context(),
		&videocontract.IsVisibleToRequest{VideoIds: []string{uuid.NewV7().String()}},
	)
	assert.Equal(t, codes.Internal, status.Code(err))
}

// collector records what reached the bus.
type collector struct {
	mu   sync.Mutex
	seen map[string]int
}

func (c *collector) handler(subject string) bus.Handler {
	return func(context.Context, bus.Message) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.seen[subject]++
		return nil
	}
}

func (c *collector) count(subject string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen[subject]
}

// Subscribe and Run together: transcode events published on the bus drive
// the video, the relay forwards the module's own events, and the sweeps
// run on their intervals.
func TestSubscribeAndRun(t *testing.T) {
	var config video.Config
	config.Sweeps.Publish = 50 * time.Millisecond
	config.Sweeps.Abandoned = 50 * time.Millisecond
	config.Sweeps.Deletions = 50 * time.Millisecond
	f := newFixture(t, config)
	e := f.env

	got := &collector{seen: map[string]int{}}
	for _, subject := range []string{
		videocontract.SubjectUploadCompleted, videocontract.SubjectPublished, videocontract.SubjectDeleted,
	} {
		require.NoError(t, f.bus.Subscribe(subject, "test", got.handler(subject)))
	}
	require.NoError(t, f.module.Subscribe())

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.module.Run(ctx) }()

	// An upload completed before Run started is relayed once it runs.
	_, uploaded := e.Uploaded(t)
	require.Eventually(
		t,
		func() bool { return got.count(videocontract.SubjectUploadCompleted) == 1 },
		5*time.Second,
		20*time.Millisecond,
	)

	require.NoError(t, f.bus.Publish(ctx, transcodecontract.SubjectJobStarted,
		&transcodecontract.TranscodeJobStarted{VideoId: uploaded.ID.String()}))
	require.Eventually(t, func() bool {
		v, err := e.Service.GetVideo(ctx, uploaded.ID)
		return err == nil && v.Status == models.StatusProcessing
	}, 5*time.Second, 20*time.Millisecond)

	require.NoError(t, f.bus.Publish(ctx, transcodecontract.SubjectJobProgressed,
		&transcodecontract.TranscodeJobProgressed{VideoId: uploaded.ID.String(), Progress: 0.5}))
	require.NoError(t, f.bus.Publish(
		ctx,
		transcodecontract.SubjectJobCompleted,
		&transcodecontract.TranscodeJobCompleted{
			VideoId:         uploaded.ID.String(),
			DurationSeconds: 3,
		},
	))
	require.Eventually(t, func() bool {
		v, err := e.Service.GetVideo(ctx, uploaded.ID)
		return err == nil && v.Status == models.StatusReady
	}, 5*time.Second, 20*time.Millisecond)

	// The scheduled-publication sweep in Run publishes a due video.
	_, err := e.DB.Exec(`update video.videos set publish_requested = true,
		scheduled_at = now() - interval '1 second' where id = $1`, uploaded.ID.String())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return got.count(videocontract.SubjectPublished) == 1 },
		5*time.Second, 20*time.Millisecond)

	// A failed job, and a deleted profile.
	_, failing := e.Uploaded(t)
	require.NoError(t, f.bus.Publish(ctx, transcodecontract.SubjectJobFailed,
		&transcodecontract.TranscodeJobFailed{VideoId: failing.ID.String(), Reason: "bad"}))
	require.Eventually(t, func() bool {
		v, err := e.Service.GetVideo(ctx, failing.ID)
		return err == nil && v.Status == models.StatusFailed
	}, 5*time.Second, 20*time.Millisecond)

	require.NoError(t, f.bus.Publish(ctx, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: failing.OwnerID.String()}))
	require.Eventually(t, func() bool { return got.count(videocontract.SubjectDeleted) == 1 },
		5*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		return e.Count(t, `select count(*) from video.object_deletions`) == 0
	}, 5*time.Second, 20*time.Millisecond, "the deletion sweep drained the queue")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop with its context")
	}
}

// A sweep that fails is logged and retried, without stopping Run.
func TestEveryKeepsGoingAfterAFailure(t *testing.T) {
	f := newFixture(t, video.Config{})
	ctx, cancel := context.WithCancel(t.Context())

	calls := 0
	f.module.every(ctx, "test", 5*time.Millisecond, func(context.Context) (int, error) {
		calls++
		switch calls {
		case 1:
			return 0, errors.New("transient")
		case 2:
			return 1, nil
		default:
			cancel()
			return 0, nil
		}
	})

	assert.Equal(t, 3, calls)
}
