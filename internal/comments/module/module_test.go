package module

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/comments"
	"github.com/franco-grobler/streamy-backend/internal/comments/api"
	"github.com/franco-grobler/streamy-backend/internal/comments/commentstest"
	"github.com/franco-grobler/streamy-backend/internal/comments/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

var reader = sdkmetric.NewManualReader()

func TestMain(m *testing.M) {
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	os.Exit(m.Run())
}

// gauge returns the last observed value of an int64 gauge, and whether one
// was observed.
func gauge(t *testing.T, name string) (int64, bool) {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == name &&
				len(g.DataPoints) > 0 {
				return g.DataPoints[0].Value, true
			}
		}
	}

	return 0, false
}

func isPermanent(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if fmt.Sprintf("%T", err) == "bus.permanentError" {
			return true
		}
	}
	return false
}

type env struct {
	db     *pgtest.DB
	module *Module
	users  *commentstest.Users
	video  *commentstest.Video
	bus    *bus.Memory
	server http.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()

	db := commentstest.NewDB(t)
	memory := bus.NewMemory(
		bus.MemoryOptions{Backoff: func(int) time.Duration { return time.Millisecond }},
	)
	t.Cleanup(func() { _ = memory.Close(context.Background()) })

	users, video := commentstest.NewUsers(), commentstest.NewVideo()
	var config comments.Config
	config.Moderation.SuspectedPatterns = []string{"http://"}
	m, err := New(config, platform.Deps{
		DB: db.DB, DSN: db.DSN, Bus: memory, Auth: authn.New(commentstest.Verifier{}, ""),
	}, Ports{Users: users, Video: video})
	require.NoError(t, err)

	mux := http.NewServeMux()
	m.Register(mux)

	return &env{
		db: db, module: m, users: users, video: video, bus: memory,
		server: apierr.Middleware(api.DefaultErrorOptions())(mux),
	}
}

func message(t *testing.T, subject string, payload proto.Message) bus.Message {
	t.Helper()
	msg, err := bus.NewMessage(t.Context(), subject, payload)
	require.NoError(t, err)
	return msg
}

func (e *env) write(t *testing.T, video, channel uuid.UUID) *models.Comment {
	t.Helper()
	c, err := e.module.store.Create(t.Context(), models.NewComment{
		VideoID: video, VideoChannelID: channel, AuthorChannelID: uuid.NewV7(),
		AuthorUserID: uuid.NewV7(), Text: "hello",
	})
	require.NoError(t, err)
	return c
}

func (e *env) counts(t *testing.T, videos ...uuid.UUID) map[string]int64 {
	t.Helper()
	ids := make([]string, len(videos))
	for i, v := range videos {
		ids[i] = v.String()
	}
	res, err := e.module.Port().
		GetCommentCounts(t.Context(), &commentscontract.GetCommentCountsRequest{VideoIds: ids})
	require.NoError(t, err)
	out := map[string]int64{}
	for id, c := range res.GetCounts() {
		out[id] = c.GetTotal()
	}
	return out
}

func TestNewRequiresItsDependencies(t *testing.T) {
	db := pgtest.New(t)
	auth := authn.New(commentstest.Verifier{}, "")
	users, video := commentstest.NewUsers(), commentstest.NewVideo()
	full := Ports{Users: users, Video: video}

	for name, tc := range map[string]struct {
		deps  platform.Deps
		ports Ports
	}{
		"database": {platform.Deps{Auth: auth}, full},
		"authn":    {platform.Deps{DB: db.DB}, full},
		"users":    {platform.Deps{DB: db.DB, Auth: auth}, Ports{Video: video}},
		"video":    {platform.Deps{DB: db.DB, Auth: auth}, Ports{Users: users}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(comments.Config{}, tc.deps, tc.ports)
			require.ErrorContains(t, err, "required")
		})
	}

	m, err := New(comments.Config{}, platform.Deps{DB: db.DB, Auth: auth}, full)
	require.NoError(t, err)
	assert.Equal(t, "comments", m.Name())
	assert.Equal(t, "comments", Migrations().Schema)
	require.ErrorContains(t, m.Subscribe(), "bus is required")
}

// A comment written over HTTP is relayed onto the bus, and the events
// comments consumes arrive off it, as the monolith runs them.
func TestEventsFlowThroughTheBus(t *testing.T) {
	e := newEnv(t)
	require.NoError(t, e.module.Subscribe())

	var (
		mu       sync.Mutex
		received []string
	)
	require.NoError(t, e.bus.Subscribe(commentscontract.SubjectCommentCreated, "test",
		func(_ context.Context, msg bus.Message) error {
			mu.Lock()
			defer mu.Unlock()
			received = append(received, msg.Subject)
			return nil
		}))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.module.Run(ctx) }()

	creator, viewer := uuid.NewV7(), uuid.NewV7()
	channel := e.users.Add(creator, "@creator")
	e.users.Add(viewer, "@viewer")
	video := e.video.Add(channel, creator)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/videos/"+video.String()+"/comments",
		bytes.NewReader([]byte(`{"text":"hello"}`)),
	)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+viewer.String())
	rec := httptest.NewRecorder()
	e.server.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(received) == 1
	}, 5*time.Second, 10*time.Millisecond)

	// The queue depth is observed while the module runs.
	depth, ok := gauge(t, "streamy.comments.moderation.queue.depth")
	assert.True(t, ok)
	assert.Zero(t, depth)

	require.NoError(t, e.bus.Publish(t.Context(), videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
			OccurredAt: timestamppb.Now(),
		}))
	require.Eventually(t, func() bool { return e.counts(t, video)[video.String()] == 0 },
		5*time.Second, 10*time.Millisecond)

	require.NoError(t, e.bus.Publish(t.Context(), userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: viewer.String()}))
	require.NoError(t, e.bus.Publish(t.Context(), videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: video.String()}))
	require.Eventually(t, func() bool {
		var n int
		_ = e.db.QueryRowContext(t.Context(), `select count(*) from comments.comments`).Scan(&n)
		return n == 0
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// Delivery is at-least-once and unordered: a redelivered profile.deleted
// must not decrement twice, and an older visibility change must not undo a
// newer one.
func TestConsumersAreIdempotentAndOrderAware(t *testing.T) {
	e := newEnv(t)
	video, channel := uuid.NewV7(), uuid.NewV7()
	keep := e.write(t, video, channel)
	gone := e.write(t, video, channel)

	profile := outbox.On(e.module.outbox, e.db.DB, consumerProfileDeleted, e.module.deleteProfile)
	msg := message(t, userscontract.SubjectProfileDeleted, &userscontract.UsersProfileDeleted{
		UserId: gone.AuthorUserID.String(), ChannelIds: []string{gone.AuthorChannelID.String()},
	})
	for range 3 {
		require.NoError(t, profile(t.Context(), msg))
	}
	assert.Equal(t, int64(1), e.counts(t, video)[video.String()], "counted down once")
	var deleted int
	require.NoError(t, e.db.QueryRowContext(
		t.Context(),
		`select count(*) from comments.outbox where subject = $1`,
		commentscontract.SubjectCommentDeleted,
	).Scan(&deleted))
	assert.Equal(t, 1, deleted, "announced once")

	visibility := outbox.On(
		e.module.outbox,
		e.db.DB,
		consumerVisibilityChanged,
		e.module.visibilityChanged,
	)
	now := time.Now()
	newer := message(
		t,
		videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PUBLIC,
			OccurredAt: timestamppb.New(now),
		},
	)
	older := message(
		t,
		videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
			OccurredAt: timestamppb.New(now.Add(-time.Minute)),
		},
	)
	require.NoError(t, visibility(t.Context(), newer))
	require.NoError(t, visibility(t.Context(), older))
	assert.Equal(t, int64(1), e.counts(t, video)[video.String()], "the stale private did not win")

	// Without an occurred_at, the envelope's time orders it.
	latest := message(
		t,
		videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
		},
	)
	latest.OccurredAt = now.Add(time.Minute)
	require.NoError(t, visibility(t.Context(), latest))
	assert.Zero(t, e.counts(t, video)[video.String()])

	deletedVideo := outbox.On(e.module.outbox, e.db.DB, consumerVideoDeleted, e.module.deleteVideo)
	del := message(
		t,
		videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: video.String()},
	)
	require.NoError(t, deletedVideo(t.Context(), del))
	require.NoError(t, deletedVideo(t.Context(), del))
	_, err := e.module.store.Get(t.Context(), keep.ID, nil)
	require.ErrorIs(t, err, models.ErrNotFound)
}

func TestMalformedEventsAreDeadLetteredNotRetried(t *testing.T) {
	e := newEnv(t)
	video := outbox.On(e.module.outbox, e.db.DB, consumerVideoDeleted, e.module.deleteVideo)
	visibility := outbox.On(
		e.module.outbox,
		e.db.DB,
		consumerVisibilityChanged,
		e.module.visibilityChanged,
	)
	profile := outbox.On(e.module.outbox, e.db.DB, consumerProfileDeleted, e.module.deleteProfile)

	for name, tc := range map[string]struct {
		h   bus.Handler
		msg bus.Message
	}{
		"video id": {video, message(t, videocontract.SubjectDeleted, &videocontract.VideoDeleted{VideoId: "x"})},
		"visibility id": {visibility, message(t, videocontract.SubjectVisibilityChanged,
			&videocontract.VideoVisibilityChanged{VideoId: "x"})},
		"user id": {profile, message(t, userscontract.SubjectProfileDeleted,
			&userscontract.UsersProfileDeleted{UserId: "x"})},
		"channel id": {profile, message(t, userscontract.SubjectProfileDeleted,
			&userscontract.UsersProfileDeleted{UserId: uuid.NewV7().String(), ChannelIds: []string{"x"}})},
		"undecodable": {profile, bus.Message{ID: uuid.NewV7(), Data: []byte{0xff, 0xff}}},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.h(t.Context(), tc.msg)
			require.Error(t, err)
			assert.True(t, isPermanent(err))
		})
	}
}

func TestPortCountsComments(t *testing.T) {
	e := newEnv(t)
	video, other, channel := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	e.write(t, video, channel)
	e.write(t, video, channel)

	got := e.counts(t, video, video, other)
	assert.Equal(t, map[string]int64{video.String(): 2, other.String(): 0}, got,
		"duplicates collapse; a video without comments is zero, not absent")

	_, err := e.module.Port().GetCommentCounts(t.Context(),
		&commentscontract.GetCommentCountsRequest{VideoIds: []string{"x"}})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	// The observer reports the backlog, and skips an observation it cannot
	// read rather than reporting zero.
	e.write(t, video, channel)
	_, err = e.module.store.ReplaceSettings(
		t.Context(),
		models.Settings{ChannelID: channel, Policy: models.PolicyHoldAll},
	)
	require.NoError(t, err)
	e.write(t, video, channel)
	registration, err := comments.Meter.RegisterCallback(e.module.observeQueue, comments.QueueDepth)
	require.NoError(t, err)
	depth, ok := gauge(t, "streamy.comments.moderation.queue.depth")
	assert.True(t, ok)
	assert.Equal(t, int64(1), depth)

	require.NoError(t, e.db.Close())
	_, ok = gauge(t, "streamy.comments.moderation.queue.depth")
	assert.False(t, ok)
	require.NoError(t, registration.Unregister())

	_, err = e.module.Port().GetCommentCounts(t.Context(),
		&commentscontract.GetCommentCountsRequest{VideoIds: []string{video.String()}})
	assert.Equal(t, codes.Internal, status.Code(err))
}
