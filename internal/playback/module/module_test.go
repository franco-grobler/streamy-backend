package module

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	"github.com/franco-grobler/streamy-backend/internal/playback/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	"github.com/franco-grobler/streamy-backend/pkg/cache/valkeytest"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

type videoPort struct{ visible bool }

func (v videoPort) GetVideos(
	_ context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	out := map[string]*videocontract.Video{}
	for _, id := range req.GetVideoIds() {
		out[id] = &videocontract.Video{Id: id, DurationSeconds: 600}
	}

	return &videocontract.GetVideosResponse{Videos: out}, nil
}

func (v videoPort) IsVisibleTo(
	_ context.Context,
	req *videocontract.IsVisibleToRequest,
) (*videocontract.IsVisibleToResponse, error) {
	out := map[string]bool{}
	for _, id := range req.GetVideoIds() {
		out[id] = v.visible
	}

	return &videocontract.IsVisibleToResponse{Visible: out}, nil
}

type transcodePort struct{}

func (transcodePort) GetJobStatus(
	context.Context,
	*transcodecontract.GetJobStatusRequest,
) (*transcodecontract.GetJobStatusResponse, error) {
	return nil, errors.New("unused")
}

func (transcodePort) GetRenditions(
	context.Context,
	*transcodecontract.GetRenditionsRequest,
) (*transcodecontract.GetRenditionsResponse, error) {
	return &transcodecontract.GetRenditionsResponse{}, nil
}

type env struct {
	db     *pgtest.DB
	module *Module
}

// newEnv builds the module on a fresh database, with its live sessions in
// memory, or in Valkey when live is valkey (skipping without one). The
// module keeps its keys under its fixed prefix, so it gets a Valkey database
// of its own, emptied first; this package's tests do not run in parallel.
func newEnv(t *testing.T, live ...string) *env {
	t.Helper()
	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	store, err := blob.NewLocal(t.TempDir(), "http://blob.test", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	config := playback.Config{}
	config.Heartbeat.FlushInterval = 10 * time.Millisecond
	deps := platform.Deps{
		DB:   db.DB,
		DSN:  db.DSN,
		Bus:  bus.NewMemory(bus.MemoryOptions{}),
		Blob: store,
	}
	if len(live) > 0 && live[0] == playback.StoreValkey {
		config.Sessions.Store = playback.StoreValkey
		deps.Valkey = valkeytest.New(t, 3)
		require.NoError(
			t,
			deps.Valkey.Do(context.Background(), deps.Valkey.B().Flushdb().Build()).Error(),
		)
	}
	m, err := New(
		config,
		deps,
		Ports{Video: videoPort{visible: true}, Transcode: transcodePort{}},
	)
	require.NoError(t, err)

	return &env{db: db, module: m}
}

func deliver[T any, PT interface {
	*T
	proto.Message
}](t *testing.T, e *env, consumer, subject string, h outbox.TypedHandler[PT], payload PT) {
	t.Helper()
	msg, err := bus.NewMessage(context.Background(), subject, payload)
	require.NoError(t, err)
	handler := outbox.On[T, PT](e.module.outbox, e.db.DB, consumer, h)
	require.NoError(t, handler(context.Background(), msg))
	require.NoError(t, handler(context.Background(), msg), "a redelivery is a no-op")
}

func (e *env) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.db.QueryRow(query, args...).Scan(&n))

	return n
}

// session opens a signed-in session and plays it past the view threshold.
func (e *env) session(t *testing.T, video, viewer uuid.UUID) models.SessionRecord {
	t.Helper()
	ctx := context.Background()
	rec, err := e.module.recorder.Open(
		ctx,
		services.NewSession{VideoID: video, ViewerID: &viewer, Duration: 1},
	)
	require.NoError(t, err)
	time.Sleep(1100 * time.Millisecond)
	require.NoError(t, e.module.recorder.Heartbeat(ctx, rec.ID, services.Sample{Position: 1}))
	require.NoError(t, e.module.recorder.End(ctx, rec.ID))

	return rec
}

// eachStore runs fn with the live sessions in memory, then in Valkey.
func eachStore(t *testing.T, fn func(t *testing.T, live string)) {
	t.Helper()
	for _, live := range []string{playback.StoreMemory, playback.StoreValkey} {
		t.Run(live, func(t *testing.T) { fn(t, live) })
	}
}

func TestNewValidates(t *testing.T) {
	_, err := New(playback.Config{}, platform.Deps{}, Ports{})
	require.Error(t, err)

	db := pgtest.New(t)
	_, err = New(playback.Config{}, platform.Deps{
		DB: db.DB, Bus: bus.NewMemory(bus.MemoryOptions{}),
		Blob: &blob.Local{},
	}, Ports{})
	require.Error(t, err, "the ports are required")

	valkeyless := playback.Config{}
	valkeyless.Sessions.Store = playback.StoreValkey
	_, err = New(valkeyless, platform.Deps{
		DB: db.DB, Bus: bus.NewMemory(bus.MemoryOptions{}), Blob: &blob.Local{},
	}, Ports{Video: videoPort{}, Transcode: transcodePort{}})
	require.ErrorContains(t, err, "no Valkey is configured")

	bad := playback.Config{}
	bad.Signing.TTL, bad.Signing.MaxTTL = time.Hour, time.Minute
	_, err = New(bad, platform.Deps{}, Ports{})
	require.Error(t, err)
}

func TestProfileDeletedRemovesTheViewersRows(t *testing.T) {
	eachStore(t, func(t *testing.T, live string) {
		e := newEnv(t, live)
		viewer, other := uuid.NewV7(), uuid.NewV7()
		video := uuid.NewV7()
		e.session(t, video, viewer)
		e.session(t, video, other)
		require.Equal(t, 2, e.count(t, `select count(*) from playback.resume_positions`))
		require.Equal(t, 2, e.count(t, `select count(*) from playback.recent_views`))

		deliver(
			t,
			e,
			consumerProfile,
			userscontract.SubjectProfileDeleted,
			e.module.onProfileDeleted,
			&userscontract.UsersProfileDeleted{
				UserId:     viewer.String(),
				OccurredAt: timestamppb.Now(),
			},
		)

		assert.Equal(
			t,
			0,
			e.count(
				t,
				`select count(*) from playback.sessions where viewer_id = $1`,
				viewer.String(),
			),
		)
		assert.Equal(t, 1, e.count(t, `select count(*) from playback.resume_positions`))
		assert.Equal(t, 1, e.count(t, `select count(*) from playback.recent_views`))
		assert.Equal(
			t,
			2,
			e.count(
				t,
				`select count(*) from playback.outbox where subject = 'streamy.playback.view.recorded'`,
			),
		)
	})
}

func TestVideoEvents(t *testing.T) {
	eachStore(t, func(t *testing.T, live string) {
		e := newEnv(t, live)
		ctx := context.Background()
		video := uuid.NewV7()
		e.session(t, video, uuid.NewV7())
		open, err := e.module.recorder.Open(ctx, services.NewSession{VideoID: video, ClientID: "c"})
		require.NoError(t, err)

		// Made private: the open session ends.
		at := time.Now()
		deliver(
			t,
			e,
			consumerVisibility,
			videocontract.SubjectVisibilityChanged,
			e.module.onVisibility,
			&videocontract.VideoVisibilityChanged{
				VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
				OccurredAt: timestamppb.New(at),
			},
		)
		assert.ErrorIs(
			t,
			e.module.recorder.Heartbeat(ctx, open.ID, services.Sample{Position: 1}),
			models.ErrEnded,
		)

		// An older change, arriving late, is ignored; a public one changes nothing.
		deliver(
			t,
			e,
			consumerVisibility,
			videocontract.SubjectVisibilityChanged,
			e.module.onVisibility,
			&videocontract.VideoVisibilityChanged{
				VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
				OccurredAt: timestamppb.New(at.Add(-time.Hour)),
			},
		)
		deliver(
			t,
			e,
			consumerVisibility,
			videocontract.SubjectVisibilityChanged,
			e.module.onVisibility,
			&videocontract.VideoVisibilityChanged{
				VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PUBLIC,
				OccurredAt: timestamppb.New(at.Add(time.Hour)),
			},
		)

		deliver(t, e, consumerUpdated, videocontract.SubjectUpdated, e.module.onVideoUpdated,
			&videocontract.VideoUpdated{VideoId: video.String()})
		deliver(
			t,
			e,
			consumerJobCompleted,
			transcodecontract.SubjectJobCompleted,
			e.module.onJobCompleted,
			&transcodecontract.TranscodeJobCompleted{VideoId: video.String()},
		)

		deliver(t, e, consumerDeleted, videocontract.SubjectDeleted, e.module.onVideoDeleted,
			&videocontract.VideoDeleted{VideoId: video.String()})
		require.NoError(t, e.module.recorder.Flush(ctx))
		for _, table := range []string{"sessions", "resume_positions", "recent_views", "video_visibility"} {
			assert.Equal(t, 0, e.count(t, `select count(*) from playback.`+table), table)
		}
	})
}

func TestMalformedEventsAreDeadLettered(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, err := range []error{
		e.module.onJobCompleted(ctx, nil, bus.Message{}, &transcodecontract.TranscodeJobCompleted{VideoId: "x"}),
		e.module.onVideoUpdated(ctx, nil, bus.Message{}, &videocontract.VideoUpdated{VideoId: "x"}),
		e.module.onVisibility(ctx, nil, bus.Message{}, &videocontract.VideoVisibilityChanged{VideoId: "x"}),
		e.module.onVideoDeleted(ctx, nil, bus.Message{}, &videocontract.VideoDeleted{VideoId: "x"}),
		e.module.onProfileDeleted(ctx, nil, bus.Message{}, &userscontract.UsersProfileDeleted{UserId: "x"}),
	} {
		require.Error(t, err)
	}
}

func TestSubscribeRegisterAndRun(t *testing.T) {
	e := newEnv(t)
	assert.Equal(t, "playback", e.module.Name())
	assert.Equal(t, "playback", Migrations().Schema)
	require.NoError(t, e.module.Subscribe())

	e.module.deps.Auth = authn.New(nil, "")
	mux := http.NewServeMux()
	e.module.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(
		rec,
		httptest.NewRequest("GET", "/playback/"+uuid.NewV7().String()+"/position", nil),
	)
	assert.NotEqual(t, http.StatusNotFound, rec.Code, "the route is mounted")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.module.Run(ctx) }()

	s, err := e.module.recorder.Open(
		context.Background(),
		services.NewSession{VideoID: uuid.NewV7(), ClientID: "c"},
	)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return e.count(
			t,
			`select count(*) from playback.sessions where id = $1`,
			s.ID.String(),
		) == 1
	}, 5*time.Second, 10*time.Millisecond, "the flush loop writes the session")

	cancel()
	require.NoError(t, <-done)
}
