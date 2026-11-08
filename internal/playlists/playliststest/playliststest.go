// Package playliststest is the playlists module's test harness: fakes for the
// users and video ports, a controllable clock, an authenticator that maps
// test tokens to users, and an environment with a migrated database.
package playliststest

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/franco-grobler/streamy-backend/internal/playlists"
	"github.com/franco-grobler/streamy-backend/internal/playlists/services"
	playlistsmigrations "github.com/franco-grobler/streamy-backend/migrations/playlists"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// ErrDown is what a fake port returns when it is told to fail.
var ErrDown = status.Error(codes.Unavailable, "down")

// Users fakes the users port.
type Users struct {
	// Embedded for the operations this module does not consume, such as
	// GetViewerPreferences: calling one panics.
	userscontract.Port

	mu       sync.Mutex
	channels map[string]*userscontract.Channel
	byUser   map[string]string

	// ChannelsErr fails GetChannels; ForUserErr fails GetChannelForUser.
	ChannelsErr error
	ForUserErr  error
	// Calls counts calls by operation.
	Calls map[string]int
}

var _ userscontract.Port = (*Users)(nil)

// NewUsers returns a fake with no channels.
func NewUsers() *Users {
	return &Users{
		channels: map[string]*userscontract.Channel{},
		byUser:   map[string]string{},
		Calls:    map[string]int{},
	}
}

// Give records that user publishes as a new channel, and returns it.
func (u *Users) Give(user uuid.UUID) uuid.UUID {
	u.mu.Lock()
	defer u.mu.Unlock()

	id := uuid.NewV7()
	u.channels[id.String()] = &userscontract.Channel{Id: id.String(), UserId: user.String()}
	u.byUser[user.String()] = id.String()

	return id
}

func (u *Users) count(op string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.Calls[op]++
}

// Count returns how many times op was called.
func (u *Users) Count(op string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.Calls[op]
}

// GetChannels implements users.Port.
func (u *Users) GetChannels(
	_ context.Context,
	req *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	u.count("GetChannels")
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.ChannelsErr != nil {
		return nil, u.ChannelsErr
	}

	res := &userscontract.GetChannelsResponse{Channels: map[string]*userscontract.Channel{}}
	for _, id := range req.GetChannelIds() {
		if c, ok := u.channels[id]; ok {
			res.Channels[id] = c
		}
	}

	return res, nil
}

// GetChannelByHandle implements users.Port; playlists never calls it.
func (u *Users) GetChannelByHandle(
	context.Context,
	*userscontract.GetChannelByHandleRequest,
) (*userscontract.GetChannelByHandleResponse, error) {
	return nil, errors.New("playliststest: GetChannelByHandle is not faked")
}

// GetChannelForUser implements users.Port.
func (u *Users) GetChannelForUser(
	_ context.Context,
	req *userscontract.GetChannelForUserRequest,
) (*userscontract.GetChannelForUserResponse, error) {
	u.count("GetChannelForUser")
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.ForUserErr != nil {
		return nil, u.ForUserErr
	}

	id, ok := u.byUser[req.GetUserId()]
	if !ok {
		return &userscontract.GetChannelForUserResponse{}, nil
	}

	return &userscontract.GetChannelForUserResponse{Channel: u.channels[id]}, nil
}

// Video fakes the video port over a set of videos, each with an owner.
type Video struct {
	mu     sync.Mutex
	videos map[string]*videocontract.Video
	owners map[string]string

	// GetErr fails GetVideos; VisibleErr fails IsVisibleTo.
	GetErr     error
	VisibleErr error
	// Calls counts calls by operation.
	Calls map[string]int
}

var _ videocontract.Port = (*Video)(nil)

// NewVideo returns a fake with no videos.
func NewVideo() *Video {
	return &Video{
		videos: map[string]*videocontract.Video{},
		owners: map[string]string{},
		Calls:  map[string]int{},
	}
}

// Publish adds a published, public video owned by owner, with a thumbnail.
func (v *Video) Publish(owner uuid.UUID) uuid.UUID {
	v.mu.Lock()
	defer v.mu.Unlock()

	id := uuid.NewV7()
	v.videos[id.String()] = &videocontract.Video{
		Id:           id.String(),
		Title:        "Video " + id.String()[:8],
		Status:       videocontract.Status_STATUS_PUBLISHED,
		Visibility:   videocontract.Visibility_VISIBILITY_PUBLIC,
		ThumbnailUrl: "https://img.test/" + id.String() + ".jpg",
	}
	v.owners[id.String()] = owner.String()

	return id
}

// SetVisibility changes a video's visibility.
func (v *Video) SetVisibility(id uuid.UUID, vis videocontract.Visibility) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.videos[id.String()].Visibility = vis
}

// Delete removes a video.
func (v *Video) Delete(id uuid.UUID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.videos, id.String())
}

// Count returns how many times op was called.
func (v *Video) Count(op string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.Calls[op]
}

// GetVideos implements video.Port.
func (v *Video) GetVideos(
	_ context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.Calls["GetVideos"]++

	if v.GetErr != nil {
		return nil, v.GetErr
	}

	res := &videocontract.GetVideosResponse{Videos: map[string]*videocontract.Video{}}
	for _, id := range req.GetVideoIds() {
		if got, ok := v.videos[id]; ok {
			res.Videos[id] = proto.Clone(got).(*videocontract.Video)
		}
	}

	return res, nil
}

// IsVisibleTo implements video.Port as video does: the owner always, anyone
// else when the video is published and not private.
func (v *Video) IsVisibleTo(
	_ context.Context,
	req *videocontract.IsVisibleToRequest,
) (*videocontract.IsVisibleToResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.Calls["IsVisibleTo"]++

	if v.VisibleErr != nil {
		return nil, v.VisibleErr
	}

	res := &videocontract.IsVisibleToResponse{Visible: map[string]bool{}}
	for _, id := range req.GetVideoIds() {
		got, ok := v.videos[id]
		if !ok {
			continue
		}
		res.Visible[id] = (req.GetViewerId() != "" && v.owners[id] == req.GetViewerId()) ||
			(got.GetStatus() == videocontract.Status_STATUS_PUBLISHED &&
				got.GetVisibility() != videocontract.Visibility_VISIBILITY_PRIVATE)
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

// Tokens maps test bearer tokens to users. It is the Verifier behind a real
// authn.Authenticator, so token handling is the production path.
type Tokens struct {
	mu sync.Mutex
	m  map[string]uuid.UUID
}

// NewTokens returns an empty token table.
func NewTokens() *Tokens { return &Tokens{m: map[string]uuid.UUID{}} }

// Issue returns a token for user.
func (t *Tokens) Issue(user uuid.UUID) string {
	t.mu.Lock()
	defer t.mu.Unlock()

	token := "token-" + user.String()
	t.m[token] = user

	return token
}

// VerifyToken implements authn.Verifier.
func (t *Tokens) VerifyToken(token string) (*jwt.Claims, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	id, ok := t.m[token]
	if !ok {
		return nil, errors.New("unknown token")
	}

	claims := &jwt.Claims{Type: jwt.Access}
	claims.Subject = id.String()

	return claims, nil
}

// Env is one test's playlists module surroundings.
type Env struct {
	DB      *pgtest.DB
	Users   *Users
	Video   *Video
	Clock   *Clock
	Config  playlists.Config
	Service *services.Service
}

// Migrations is the module's migration set.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: playlistsmigrations.FS()}
}

// New builds an environment with a migrated database, skipping t without
// one, fake ports and the service.
func New(t testing.TB) *Env {
	t.Helper()
	return NewWithConfig(t, playlists.Config{})
}

// NewWithConfig is New with the given configuration.
func NewWithConfig(t testing.TB, config playlists.Config) *Env {
	t.Helper()

	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	e := &Env{
		DB:     db,
		Users:  NewUsers(),
		Video:  NewVideo(),
		Clock:  &Clock{t: time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)},
		Config: config.WithDefaults(),
	}

	e.Service, err = services.New(db.DB, services.Ports{Users: e.Users, Video: e.Video},
		e.Config, services.WithClock(e.Clock.Now))
	require.NoError(t, err)

	return e
}

// Message wraps a payload in an envelope stamped with the env's clock.
func (e *Env) Message(t testing.TB, subject string, payload proto.Message) bus.Message {
	t.Helper()

	msg, err := bus.NewMessage(context.Background(), subject, payload)
	require.NoError(t, err)
	msg.OccurredAt = e.Clock.Now()

	return msg
}

// Apply runs a consumer on a payload in its own transaction, as
// outbox.Consume would.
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

	rows, err := e.DB.Query(`select subject, payload from playlist.outbox order by id`)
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
