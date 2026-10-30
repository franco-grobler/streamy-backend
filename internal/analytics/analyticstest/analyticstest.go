// Package analyticstest is the analytics module's test harness: fakes for
// the ports it consumes, a controllable clock, and an environment with a
// migrated database, the service, and its ingest buffer running.
package analyticstest

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	"github.com/franco-grobler/streamy-backend/internal/analytics/services"
	analyticsmigrations "github.com/franco-grobler/streamy-backend/migrations/analytics"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// Unavailable is the error a fake returns when told to fail.
var Unavailable = status.Error(codes.Unavailable, "fake: unavailable")

// Users fakes the users port: who owns which channel.
type Users struct {
	userscontract.Port

	mu       sync.Mutex
	byUser   map[string]string
	channels map[string]bool
	// Err, when set, fails every call.
	Err error
}

// NewUsers returns an empty fake.
func NewUsers() *Users {
	return &Users{byUser: map[string]string{}, channels: map[string]bool{}}
}

// Give records that user owns a new channel, and returns it.
func (u *Users) Give(user uuid.UUID) uuid.UUID {
	u.mu.Lock()
	defer u.mu.Unlock()

	channel := uuid.NewV7()
	u.byUser[user.String()] = channel.String()
	u.channels[channel.String()] = true

	return channel
}

// SetErr sets or clears the failure.
func (u *Users) SetErr(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.Err = err
}

// GetChannelForUser implements users.Port; a user with no channel is
// NotFound, as the real port answers.
func (u *Users) GetChannelForUser(
	_ context.Context,
	req *userscontract.GetChannelForUserRequest,
) (*userscontract.GetChannelForUserResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.Err != nil {
		return nil, u.Err
	}
	channel, ok := u.byUser[req.GetUserId()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no channel")
	}

	return &userscontract.GetChannelForUserResponse{Channel: &userscontract.Channel{
		Id: channel, UserId: req.GetUserId(),
	}}, nil
}

// GetChannels implements users.Port.
func (u *Users) GetChannels(
	_ context.Context,
	req *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.Err != nil {
		return nil, u.Err
	}
	res := &userscontract.GetChannelsResponse{Channels: map[string]*userscontract.Channel{}}
	for _, id := range req.GetChannelIds() {
		if u.channels[id] {
			res.Channels[id] = &userscontract.Channel{Id: id}
		}
	}

	return res, nil
}

// Video fakes the video port's GetVideos.
type Video struct {
	videocontract.Port

	mu     sync.Mutex
	videos map[string]*videocontract.Video
	// Err, when set, fails every call.
	Err   error
	Calls int
}

// NewVideo returns an empty fake.
func NewVideo() *Video {
	return &Video{videos: map[string]*videocontract.Video{}}
}

// Add records a video and returns its id.
func (v *Video) Add(
	channel uuid.UUID,
	title string,
	duration int32,
	published time.Time,
) uuid.UUID {
	v.mu.Lock()
	defer v.mu.Unlock()

	id := uuid.NewV7()
	v.videos[id.String()] = &videocontract.Video{
		Id: id.String(), ChannelId: channel.String(), Title: title,
		DurationSeconds: duration, PublishedAt: timestamppb.New(published),
	}

	return id
}

// SetErr sets or clears the failure.
func (v *Video) SetErr(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.Err = err
}

// GetVideos implements video.Port.
func (v *Video) GetVideos(
	_ context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.Calls++

	if v.Err != nil {
		return nil, v.Err
	}
	res := &videocontract.GetVideosResponse{Videos: map[string]*videocontract.Video{}}
	for _, id := range req.GetVideoIds() {
		if found, ok := v.videos[id]; ok {
			res.Videos[id] = found
		}
	}

	return res, nil
}

// Clock is a settable clock.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// Now returns the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// Start is the time every environment's clock starts at: midday.
var Start = time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)

// Env is one test's analytics module surroundings.
type Env struct {
	DB      *pgtest.DB
	Users   *Users
	Video   *Video
	Clock   *Clock
	Config  analytics.Config
	Service *services.Service
}

// Migrations is the module's migration set.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: analyticsmigrations.FS()}
}

// TestConfig rolls windows as often as asked and flushes without lingering.
func TestConfig() analytics.Config {
	var c analytics.Config
	c.Rollup.HourlyEvery = time.Nanosecond
	c.Rollup.DailyEvery = time.Nanosecond
	c.Rollup.RetentionBuckets = 10

	return c.WithDefaults()
}

// New builds an environment over a migrated database, skipping without
// one, and runs the service's ingest buffer until the test ends.
func New(t testing.TB) *Env {
	t.Helper()
	return NewWith(t, TestConfig())
}

// NewWith is New with a configuration of the test's own.
func NewWith(t testing.TB, c analytics.Config) *Env {
	t.Helper()

	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	e := &Env{
		DB: db, Users: NewUsers(), Video: NewVideo(),
		Clock: &Clock{t: Start}, Config: c,
	}
	e.Service = e.Build(t, c)
	e.Run(t, e.Service)

	return e
}

// Build makes another service over the env's database and fakes.
func (e *Env) Build(t testing.TB, c analytics.Config) *services.Service {
	t.Helper()

	svc, err := services.New(e.DB.DB, services.Ports{Users: e.Users, Video: e.Video}, c,
		services.WithClock(e.Clock.Now))
	require.NoError(t, err)

	return svc
}

// Run runs a service's ingest buffer until the test ends.
func (e *Env) Run(t testing.TB, svc *services.Service) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.RunIngest(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// Message wraps a payload in an envelope stamped with the env's clock.
func (e *Env) Message(t testing.TB, subject string, payload proto.Message) bus.Message {
	t.Helper()

	msg, err := bus.NewMessage(context.Background(), subject, payload)
	require.NoError(t, err)
	msg.OccurredAt = e.Clock.Now()

	return msg
}

// Ingest delivers a payload to the ingest consumer for its subject and
// requires it to succeed. It returns the message, for redelivery.
func (e *Env) Ingest(t testing.TB, subject string, payload proto.Message) bus.Message {
	t.Helper()

	msg := e.Message(t, subject, payload)
	e.Deliver(t, msg)

	return msg
}

// Deliver hands msg to the ingest consumer for its subject, as the bus
// would, and requires it to succeed.
func (e *Env) Deliver(t testing.TB, msg bus.Message) {
	t.Helper()

	handler, ok := e.Service.IngestHandlers()[msg.Subject]
	require.True(t, ok, "no ingest consumer for %s", msg.Subject)
	require.NoError(t, handler(context.Background(), msg))
}

// Apply runs a catalogue consumer on a payload in its own transaction.
func Apply[PT proto.Message](
	t testing.TB,
	e *Env,
	subject string,
	payload PT,
	h func(context.Context, *sql.Tx, bus.Message, PT) error,
) {
	t.Helper()
	msg := e.Message(t, subject, payload)
	require.NoError(t, pg.InTx(context.Background(), e.DB.DB, func(tx *sql.Tx) error {
		return h(context.Background(), tx, msg, payload)
	}))
}

// Publish records a published video in the catalogue.
func (e *Env) Publish(t testing.TB, video, channel uuid.UUID, duration int32) {
	t.Helper()
	Apply(t, e, videocontract.SubjectPublished, &videocontract.VideoPublished{
		VideoId: video.String(), ChannelId: channel.String(), DurationSeconds: duration,
		PublishedAt: timestamppb.New(e.Clock.Now()),
		Visibility:  videocontract.Visibility_VISIBILITY_PUBLIC,
	}, e.Service.OnVideoPublished)
}

// RollAll rolls up until no window is dirty.
func (e *Env) RollAll(t testing.TB) {
	t.Helper()
	for range 20 {
		n, err := e.Service.Rollup(context.Background())
		require.NoError(t, err)
		if n == 0 {
			return
		}
	}
	t.Fatal("rollups did not settle")
}

// Count runs a count query.
func (e *Env) Count(t testing.TB, query string, args ...any) int64 {
	t.Helper()

	var n int64
	require.NoError(t, e.DB.QueryRow(query, args...).Scan(&n))

	return n
}

// Exec runs a statement.
func (e *Env) Exec(t testing.TB, query string, args ...any) {
	t.Helper()

	_, err := e.DB.Exec(query, args...)
	require.NoError(t, err)
}
