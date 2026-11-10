// Package notificationstest is the notifications module's test harness:
// fakes for the ports it consumes, a controllable clock, and an environment
// with a migrated database and the service built over them.
package notificationstest

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/franco-grobler/streamy-backend/internal/notifications"
	"github.com/franco-grobler/streamy-backend/internal/notifications/services"
	notificationsmigrations "github.com/franco-grobler/streamy-backend/migrations/notifications"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// Unavailable is the error a fake returns when told to fail.
var Unavailable = status.Error(codes.Unavailable, "fake: unavailable")

// Users fakes the users port's GetChannels and GetViewerPreferences.
type Users struct {
	userscontract.Port

	mu         sync.Mutex
	channels   map[string]*userscontract.Channel
	restricted map[string]bool
	noProfile  map[string]bool
	// Err, when set, fails every call.
	Err   error
	Calls int
	// PrefsErr, when set, fails GetViewerPreferences alone.
	PrefsErr   error
	PrefsCalls int
}

// NewUsers returns an empty fake.
func NewUsers() *Users {
	return &Users{
		channels:   map[string]*userscontract.Channel{},
		restricted: map[string]bool{},
		noProfile:  map[string]bool{},
	}
}

// Restrict turns viewer's restricted mode on. Any other viewer has it off.
func (u *Users) Restrict(viewer uuid.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.restricted[viewer.String()] = true
}

// NoProfile makes GetViewerPreferences leave viewer out, as users does for a
// viewer it holds no profile for.
func (u *Users) NoProfile(viewer uuid.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.noProfile[viewer.String()] = true
}

// SetPrefsErr sets or clears the GetViewerPreferences failure.
func (u *Users) SetPrefsErr(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.PrefsErr = err
}

// GetViewerPreferences implements users.Port.
func (u *Users) GetViewerPreferences(
	_ context.Context,
	req *userscontract.GetViewerPreferencesRequest,
) (*userscontract.GetViewerPreferencesResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.PrefsCalls++

	if u.PrefsErr != nil {
		return nil, u.PrefsErr
	}

	res := &userscontract.GetViewerPreferencesResponse{
		Preferences: map[string]*userscontract.ViewerPreferences{},
	}
	for _, id := range req.GetViewerIds() {
		if !u.noProfile[id] {
			res.Preferences[id] = &userscontract.ViewerPreferences{
				RestrictedMode: u.restricted[id],
			}
		}
	}

	return res, nil
}

// Channel records a channel owned by owner and returns its id.
func (u *Users) Channel(owner uuid.UUID, title string) uuid.UUID {
	u.mu.Lock()
	defer u.mu.Unlock()

	id := uuid.NewV7()
	u.channels[id.String()] = &userscontract.Channel{
		Id: id.String(), UserId: owner.String(), Title: title,
		AvatarUrl: "https://img.test/" + id.String(),
	}

	return id
}

// SetErr sets or clears the failure.
func (u *Users) SetErr(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.Err = err
}

// GetChannels implements users.Port.
func (u *Users) GetChannels(
	_ context.Context,
	req *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.Calls++

	if u.Err != nil {
		return nil, u.Err
	}

	res := &userscontract.GetChannelsResponse{Channels: map[string]*userscontract.Channel{}}
	for _, id := range req.GetChannelIds() {
		if c, ok := u.channels[id]; ok {
			res.Channels[id] = c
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

// Add records a video on a channel and returns its id.
func (v *Video) Add(channel uuid.UUID, title string) uuid.UUID {
	v.mu.Lock()
	defer v.mu.Unlock()

	id := uuid.NewV7()
	v.videos[id.String()] = &videocontract.Video{
		Id: id.String(), ChannelId: channel.String(), Title: title,
		ThumbnailUrl: "https://img.test/thumb/" + id.String(),
	}

	return id
}

// AgeRestrict marks a video age-restricted.
func (v *Video) AgeRestrict(id uuid.UUID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.videos[id.String()].AgeRestricted = true
}

// Corrupt gives a video a channel id that does not parse.
func (v *Video) Corrupt(id uuid.UUID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.videos[id.String()].ChannelId = "not-a-uuid"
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

// Engagement fakes GetSubscriberIDs over an in-memory list per channel,
// paginated with an opaque cursor: the last id of the previous page.
type Engagement struct {
	engagementcontract.Port

	mu          sync.Mutex
	subscribers map[string][]string
	// Err, when set, fails every call.
	Err error
	// FailAt, when positive, fails the call with that number (one-based)
	// and only that one.
	FailAt int
	Calls  int
	// Limits records the limit of every call.
	Limits []int32
}

// NewEngagement returns an empty fake.
func NewEngagement() *Engagement {
	return &Engagement{subscribers: map[string][]string{}}
}

// Subscribe adds n new subscribers to channel and returns them, in the
// order the fake pages through them.
func (e *Engagement) Subscribe(channel uuid.UUID, n int) []uuid.UUID {
	e.mu.Lock()
	defer e.mu.Unlock()

	out := make([]uuid.UUID, n)
	list := e.subscribers[channel.String()]
	for i := range out {
		out[i] = uuid.NewV7()
		list = append(list, out[i].String())
	}
	slices.Sort(list)
	e.subscribers[channel.String()] = list

	return out
}

// Add subscribes the given users to channel.
func (e *Engagement) Add(channel uuid.UUID, users ...uuid.UUID) {
	e.mu.Lock()
	defer e.mu.Unlock()

	list := e.subscribers[channel.String()]
	for _, u := range users {
		list = append(list, u.String())
	}
	slices.Sort(list)
	e.subscribers[channel.String()] = list
}

// CallCount is how many calls were made.
func (e *Engagement) CallCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.Calls
}

// SetErr sets or clears the failure.
func (e *Engagement) SetErr(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Err = err
}

// GetSubscriberIDs implements engagement.Port.
func (e *Engagement) GetSubscriberIDs(
	_ context.Context,
	req *engagementcontract.GetSubscriberIDsRequest,
) (*engagementcontract.GetSubscriberIDsResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Calls++
	e.Limits = append(e.Limits, req.GetLimit())

	if e.Err != nil || e.FailAt == e.Calls {
		if e.Err != nil {
			return nil, e.Err
		}
		return nil, Unavailable
	}

	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 100
	}

	list := e.subscribers[req.GetChannelId()]
	start := 0
	if c := req.GetCursor(); c != "" {
		start, _ = slices.BinarySearch(list, c)
		if start < len(list) && list[start] == c {
			start++
		}
	}
	end := min(start+limit, len(list))

	res := &engagementcontract.GetSubscriberIDsResponse{
		SubscriberIds: slices.Clone(list[start:end]),
	}
	if end < len(list) {
		res.NextCursor = list[end-1]
	}

	return res, nil
}

// Recommendations fakes GetViewerSignals.
type Recommendations struct {
	recommendationscontract.Port

	mu      sync.Mutex
	signals map[string]*recommendationscontract.ViewerSignals
	// Err, when set, fails every call.
	Err   error
	Calls int
}

// NewRecommendations returns a fake that knows nobody: every viewer is
// absent from its answers.
func NewRecommendations() *Recommendations {
	return &Recommendations{signals: map[string]*recommendationscontract.ViewerSignals{}}
}

// Set records a viewer's signals.
func (r *Recommendations) Set(viewer uuid.UUID, s *recommendationscontract.ViewerSignals) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signals[viewer.String()] = s
}

// GetViewerSignals implements recommendations.Port.
func (r *Recommendations) GetViewerSignals(
	_ context.Context,
	req *recommendationscontract.GetViewerSignalsRequest,
) (*recommendationscontract.GetViewerSignalsResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Calls++

	if r.Err != nil {
		return nil, r.Err
	}

	res := &recommendationscontract.GetViewerSignalsResponse{
		Signals: map[string]*recommendationscontract.ViewerSignals{},
	}
	for _, id := range req.GetViewerIds() {
		if s, ok := r.signals[id]; ok {
			res.Signals[id] = s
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

// Set moves the clock to t.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// Env is one test's notifications module surroundings.
type Env struct {
	DB              *pgtest.DB
	Users           *Users
	Video           *Video
	Engagement      *Engagement
	Recommendations *Recommendations
	Clock           *Clock
	Config          notifications.Config
	Service         *services.Service
}

// Migrations is the module's migration set.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: notificationsmigrations.FS()}
}

// TestConfig uses small fan-out pages, so a test of a few hundred
// subscribers crosses several.
func TestConfig() notifications.Config {
	var c notifications.Config
	c.Fanout.PageSize = 100

	return c.WithDefaults()
}

// New builds an environment over a migrated database, skipping without
// one. Options are applied after the harness's own.
func New(t testing.TB, opts ...services.Option) *Env {
	t.Helper()

	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	e := &Env{
		DB:              db,
		Users:           NewUsers(),
		Video:           NewVideo(),
		Engagement:      NewEngagement(),
		Recommendations: NewRecommendations(),
		Clock:           &Clock{t: time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)},
		Config:          TestConfig(),
	}
	e.Service = e.Build(t, e.Config, opts...)

	return e
}

// Build makes another service over the env's database and fakes, with its
// own configuration: a second instance, as a second replica would be.
func (e *Env) Build(
	t testing.TB,
	c notifications.Config,
	opts ...services.Option,
) *services.Service {
	t.Helper()

	svc, err := services.New(e.DB.DB, e.Ports(), c,
		append([]services.Option{services.WithClock(e.Clock.Now)}, opts...)...)
	require.NoError(t, err)

	return svc
}

// Ports are the env's fakes as the service takes them.
func (e *Env) Ports() services.Ports {
	return services.Ports{
		Users:           e.Users,
		Video:           e.Video,
		Engagement:      e.Engagement,
		Recommendations: e.Recommendations,
	}
}

// Message wraps a payload in an envelope stamped with the env's clock.
func (e *Env) Message(t testing.TB, subject string, payload proto.Message) bus.Message {
	t.Helper()

	msg, err := bus.NewMessage(context.Background(), subject, payload)
	require.NoError(t, err)
	msg.OccurredAt = e.Clock.Now()

	return msg
}

// Deliver runs a consumer on msg as the bus would, through outbox.On, so
// the processed-events table drops a redelivery. It returns the handler's
// error.
func Deliver[T any, PT interface {
	*T
	proto.Message
}](
	e *Env,
	consumer string,
	msg bus.Message,
	h outbox.TypedHandler[PT],
) error {
	return outbox.On(e.Service.Outbox(), e.DB.DB, consumer, h)(context.Background(), msg)
}

// Apply runs a consumer on a payload in its own transaction and requires
// it to succeed.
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

// Event is one row of the outbox.
type Event struct {
	Subject string
	Payload []byte
}

// Events lists the outbox rows for subjects starting with prefix, oldest
// first.
func (e *Env) Events(t testing.TB, prefix string) []Event {
	t.Helper()

	rows, err := e.DB.Query(`select subject, payload from notification.outbox order by id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var out []Event
	for rows.Next() {
		var ev Event
		require.NoError(t, rows.Scan(&ev.Subject, &ev.Payload))
		if strings.HasPrefix(ev.Subject, prefix) {
			out = append(out, ev)
		}
	}
	require.NoError(t, rows.Err())

	return out
}

// Decode unmarshals an outbox payload into dst.
func Decode(t testing.TB, ev Event, dst proto.Message) {
	t.Helper()
	require.NoError(t, proto.Unmarshal(ev.Payload, dst))
}

// Count runs a count query.
func (e *Env) Count(t testing.TB, query string, args ...any) int {
	t.Helper()

	var n int
	require.NoError(t, e.DB.QueryRow(query, args...).Scan(&n))

	return n
}

// Exec runs a statement.
func (e *Env) Exec(t testing.TB, query string, args ...any) {
	t.Helper()

	_, err := e.DB.Exec(query, args...)
	require.NoError(t, err)
}
