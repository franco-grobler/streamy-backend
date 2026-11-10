// Package searchtest is the search module's test harness: fakes for the five
// ports it consumes, a controllable clock, an authenticator that maps test
// tokens to users, and an environment with a migrated database and helpers
// that publish entities to the fakes and apply their events.
package searchtest

import (
	"context"
	"database/sql"
	"errors"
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
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/search"
	"github.com/franco-grobler/streamy-backend/internal/search/services"
	searchmigrations "github.com/franco-grobler/streamy-backend/migrations/search"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// ErrDown is what a fake port returns when it is told to fail.
var ErrDown = status.Error(codes.Unavailable, "down")

// calls counts port calls by operation.
type calls struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *calls) add(op string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[op]++
}

// Count returns how many times op was called.
func (c *calls) Count(op string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[op]
}

// Users fakes the users port over a set of channels, and the viewers set
// with Restrict.
type Users struct {
	calls
	mu         sync.Mutex
	channels   map[string]*userscontract.Channel
	restricted map[string]bool
	// Err fails every call.
	Err error
	// PrefsErr fails GetViewerPreferences and GetChannelForUser alone.
	PrefsErr error
}

var _ userscontract.Port = (*Users)(nil)

// Put adds or replaces a channel.
func (u *Users) Put(c *userscontract.Channel) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.channels == nil {
		u.channels = map[string]*userscontract.Channel{}
	}
	u.channels[c.GetId()] = c
}

// Remove deletes a channel.
func (u *Users) Remove(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.channels, id)
}

// GetChannels implements users.Port.
func (u *Users) GetChannels(
	_ context.Context,
	req *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	u.add("GetChannels")
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.Err != nil {
		return nil, u.Err
	}

	res := &userscontract.GetChannelsResponse{Channels: map[string]*userscontract.Channel{}}
	for _, id := range req.GetChannelIds() {
		if c, ok := u.channels[id]; ok {
			res.Channels[id] = proto.Clone(c).(*userscontract.Channel)
		}
	}

	return res, nil
}

// GetChannelByHandle implements users.Port, ignoring case and the leading @.
func (u *Users) GetChannelByHandle(
	_ context.Context,
	req *userscontract.GetChannelByHandleRequest,
) (*userscontract.GetChannelByHandleResponse, error) {
	u.add("GetChannelByHandle")
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.Err != nil {
		return nil, u.Err
	}

	want := strings.ToLower(strings.TrimPrefix(req.GetHandle(), "@"))
	for _, c := range u.channels {
		if strings.ToLower(strings.TrimPrefix(c.GetHandle(), "@")) == want {
			return &userscontract.GetChannelByHandleResponse{Channel: c}, nil
		}
	}

	return &userscontract.GetChannelByHandleResponse{}, nil
}

// Restrict turns viewer's restricted mode on. Any other viewer has it off.
func (u *Users) Restrict(viewer uuid.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.restricted == nil {
		u.restricted = map[string]bool{}
	}
	u.restricted[viewer.String()] = true
}

// GetChannelForUser implements users.Port, from the channels' owners.
func (u *Users) GetChannelForUser(
	_ context.Context,
	req *userscontract.GetChannelForUserRequest,
) (*userscontract.GetChannelForUserResponse, error) {
	u.add("GetChannelForUser")
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.Err != nil || u.PrefsErr != nil {
		return nil, errors.Join(u.Err, u.PrefsErr)
	}

	for _, c := range u.channels {
		if c.GetUserId() == req.GetUserId() {
			return &userscontract.GetChannelForUserResponse{Channel: c}, nil
		}
	}

	return &userscontract.GetChannelForUserResponse{}, nil
}

// GetViewerPreferences implements users.Port: every viewer has a profile.
func (u *Users) GetViewerPreferences(
	_ context.Context,
	req *userscontract.GetViewerPreferencesRequest,
) (*userscontract.GetViewerPreferencesResponse, error) {
	u.add("GetViewerPreferences")
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.Err != nil || u.PrefsErr != nil {
		return nil, errors.Join(u.Err, u.PrefsErr)
	}

	res := &userscontract.GetViewerPreferencesResponse{
		Preferences: map[string]*userscontract.ViewerPreferences{},
	}
	for _, id := range req.GetViewerIds() {
		res.Preferences[id] = &userscontract.ViewerPreferences{RestrictedMode: u.restricted[id]}
	}

	return res, nil
}

// Video fakes the video port over a set of videos.
type Video struct {
	calls
	mu     sync.Mutex
	videos map[string]*videocontract.Video
	// Err fails every call.
	Err error
	// OnGet, when set, runs at the start of each GetVideos call, before the
	// fake answers: a test uses it to make something happen mid-rebuild.
	OnGet func()
}

var _ videocontract.Port = (*Video)(nil)

// Put adds or replaces a video.
func (v *Video) Put(video *videocontract.Video) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.videos == nil {
		v.videos = map[string]*videocontract.Video{}
	}
	v.videos[video.GetId()] = video
}

// Get returns a copy of a video, for a test to change and Put back.
func (v *Video) Get(id string) *videocontract.Video {
	v.mu.Lock()
	defer v.mu.Unlock()
	return proto.Clone(v.videos[id]).(*videocontract.Video)
}

// SetOnGet sets the OnGet hook.
func (v *Video) SetOnGet(hook func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.OnGet = hook
}

// Remove deletes a video.
func (v *Video) Remove(id string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.videos, id)
}

// GetVideos implements video.Port.
func (v *Video) GetVideos(
	_ context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	v.add("GetVideos")
	v.mu.Lock()
	hook := v.OnGet
	v.mu.Unlock()
	if hook != nil {
		hook()
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	if v.Err != nil {
		return nil, v.Err
	}

	res := &videocontract.GetVideosResponse{Videos: map[string]*videocontract.Video{}}
	for _, id := range req.GetVideoIds() {
		if got, ok := v.videos[id]; ok {
			res.Videos[id] = proto.Clone(got).(*videocontract.Video)
		}
	}

	return res, nil
}

// IsVisibleTo implements video.Port; search never calls it, because only
// public videos are indexed and GetVideos carries visibility for the
// query-time check.
func (v *Video) IsVisibleTo(
	context.Context,
	*videocontract.IsVisibleToRequest,
) (*videocontract.IsVisibleToResponse, error) {
	return nil, errors.New("searchtest: IsVisibleTo is not faked")
}

// Playlists fakes the playlists port over a set of playlists.
type Playlists struct {
	calls
	mu        sync.Mutex
	playlists map[string]*playlistscontract.Playlist
	// Err fails every call.
	Err error
}

var _ playlistscontract.Port = (*Playlists)(nil)

// Put adds or replaces a playlist.
func (p *Playlists) Put(pl *playlistscontract.Playlist) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.playlists == nil {
		p.playlists = map[string]*playlistscontract.Playlist{}
	}
	p.playlists[pl.GetId()] = pl
}

// GetPlaylists implements playlists.Port.
func (p *Playlists) GetPlaylists(
	_ context.Context,
	req *playlistscontract.GetPlaylistsRequest,
) (*playlistscontract.GetPlaylistsResponse, error) {
	p.add("GetPlaylists")
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.Err != nil {
		return nil, p.Err
	}

	res := &playlistscontract.GetPlaylistsResponse{
		Playlists: map[string]*playlistscontract.Playlist{},
	}
	for _, id := range req.GetPlaylistIds() {
		if got, ok := p.playlists[id]; ok {
			res.Playlists[id] = proto.Clone(got).(*playlistscontract.Playlist)
		}
	}

	return res, nil
}

// Engagement fakes the engagement port's counters.
type Engagement struct {
	calls
	engagementcontract.Port
	mu    sync.Mutex
	stats map[string]*engagementcontract.VideoStats
	// Err fails every call.
	Err error
}

// Set records a video's counters.
func (e *Engagement) Set(id string, views, likes int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stats == nil {
		e.stats = map[string]*engagementcontract.VideoStats{}
	}
	e.stats[id] = &engagementcontract.VideoStats{Views: views, Likes: likes}
}

// GetVideoStats implements engagement.Port: every video has counters, zero
// unless set.
func (e *Engagement) GetVideoStats(
	_ context.Context,
	req *engagementcontract.GetVideoStatsRequest,
) (*engagementcontract.GetVideoStatsResponse, error) {
	e.add("GetVideoStats")
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.Err != nil {
		return nil, e.Err
	}

	res := &engagementcontract.GetVideoStatsResponse{
		Stats: map[string]*engagementcontract.VideoStats{},
	}
	for _, id := range req.GetVideoIds() {
		st, ok := e.stats[id]
		if !ok {
			st = &engagementcontract.VideoStats{}
		}
		res.Stats[id] = proto.Clone(st).(*engagementcontract.VideoStats)
	}

	return res, nil
}

// Recommendations fakes RankSuggestions: by default it reverses the terms.
type Recommendations struct {
	calls
	recommendationscontract.Port
	mu sync.Mutex
	// Err fails every call; Delay holds each one, honouring the deadline.
	Err   error
	Delay time.Duration
	// Rank, when set, replaces the default reversal.
	Rank func(terms []string) []string
	// Viewers lists who each call ranked for.
	Viewers []string
}

// RankSuggestions implements recommendations.Port.
func (r *Recommendations) RankSuggestions(
	ctx context.Context,
	req *recommendationscontract.RankSuggestionsRequest,
) (*recommendationscontract.RankSuggestionsResponse, error) {
	r.add("RankSuggestions")
	r.mu.Lock()
	r.Viewers = append(r.Viewers, req.GetViewerId())
	delay, err, rank := r.Delay, r.Err, r.Rank
	r.mu.Unlock()

	if delay > 0 {
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-time.After(delay):
		}
	}
	if err != nil {
		return nil, err
	}

	terms := slices.Clone(req.GetTerms())
	if rank != nil {
		terms = rank(terms)
	} else {
		slices.Reverse(terms)
	}

	return &recommendationscontract.RankSuggestionsResponse{Terms: terms}, nil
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

// Env is one test's search module surroundings.
type Env struct {
	DB              *pgtest.DB
	Users           *Users
	Video           *Video
	Playlists       *Playlists
	Engagement      *Engagement
	Recommendations *Recommendations
	Clock           *Clock
	Config          search.Config
	Service         *services.Service
}

// Migrations is the module's migration set.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: searchmigrations.FS()}
}

// TestConfig rebuilds without pausing between batches, in batches of two, so
// a test's handful of entities spans several.
func TestConfig() search.Config {
	var c search.Config
	c.Reindex.Batch = 2
	c.Reindex.Interval = time.Millisecond
	c.Reindex.Poll = 20 * time.Millisecond

	return c.WithDefaults()
}

// New builds an environment with a migrated database, skipping t without
// one, fake ports and the service.
func New(t testing.TB) *Env {
	t.Helper()
	return NewWithConfig(t, TestConfig())
}

// NewWithConfig is New with the given configuration.
func NewWithConfig(t testing.TB, config search.Config) *Env {
	t.Helper()

	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	e := &Env{
		DB:              db,
		Users:           &Users{},
		Video:           &Video{},
		Playlists:       &Playlists{},
		Engagement:      &Engagement{},
		Recommendations: &Recommendations{},
		Clock:           &Clock{t: time.Date(2026, time.October, 28, 12, 0, 0, 0, time.UTC)},
		Config:          config.WithDefaults(),
	}

	e.Service, err = services.New(db.DB, e.Ports(), e.Config, services.WithClock(e.Clock.Now))
	require.NoError(t, err)

	return e
}

// Ports are the env's fakes as the service's ports.
func (e *Env) Ports() services.Ports {
	return services.Ports{
		Users:           e.Users,
		Video:           e.Video,
		Playlists:       e.Playlists,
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
	require.NoError(t, TryApply(t, e, subject, payload, h))
}

// TryApply is Apply, returning the consumer's error.
func TryApply[PT proto.Message](
	t testing.TB,
	e *Env,
	subject string,
	payload PT,
	h func(context.Context, *sql.Tx, bus.Message, PT) error,
) error {
	t.Helper()

	msg := e.Message(t, subject, payload)

	return pg.InTx(context.Background(), e.DB.DB, func(tx *sql.Tx) error {
		return h(context.Background(), tx, msg, payload)
	})
}

// At is the env's clock offset by d, as an event timestamp.
func (e *Env) At(d time.Duration) *timestamppb.Timestamp {
	return timestamppb.New(e.Clock.Now().Add(d))
}

// PublishVideo puts a published, public video in the video fake and applies
// its streamy.video.published event. The title, description and tags are
// what the index will hold.
func (e *Env) PublishVideo(
	t testing.TB,
	channel uuid.UUID,
	title, description string,
	tags ...string,
) uuid.UUID {
	t.Helper()

	id := uuid.NewV7()
	e.Video.Put(&videocontract.Video{
		Id:              id.String(),
		ChannelId:       channel.String(),
		Title:           title,
		Description:     description,
		Tags:            tags,
		Status:          videocontract.Status_STATUS_PUBLISHED,
		Visibility:      videocontract.Visibility_VISIBILITY_PUBLIC,
		DurationSeconds: 60,
		ThumbnailUrl:    "https://img.test/" + id.String() + ".jpg",
		PublishedAt:     timestamppb.New(e.Clock.Now()),
		UpdatedAt:       timestamppb.New(e.Clock.Now()),
	})
	Apply(t, e, videocontract.SubjectPublished, &videocontract.VideoPublished{
		VideoId: id.String(), ChannelId: channel.String(), OccurredAt: e.At(0),
	}, e.Service.OnVideoPublished)

	return id
}

// CreateChannel puts a channel in the users fake and applies its
// streamy.users.channel.created event.
func (e *Env) CreateChannel(t testing.TB, owner uuid.UUID, handle, title string) uuid.UUID {
	t.Helper()

	id := uuid.NewV7()
	e.Users.Put(&userscontract.Channel{
		Id:          id.String(),
		UserId:      owner.String(),
		Handle:      handle,
		Title:       title,
		Description: "The channel of " + title,
		AvatarUrl:   "https://img.test/avatar/" + id.String(),
		CreatedAt:   timestamppb.New(e.Clock.Now()),
	})
	Apply(t, e, userscontract.SubjectChannelCreated, &userscontract.UsersChannelCreated{
		ChannelId: id.String(), UserId: owner.String(), Handle: handle, OccurredAt: e.At(0),
	}, e.Service.OnChannelCreated)

	return id
}

// CreatePlaylist puts a public user playlist in the playlists fake and
// applies its streamy.playlists.playlist.changed event.
func (e *Env) CreatePlaylist(t testing.TB, owner, channel uuid.UUID, title string) uuid.UUID {
	t.Helper()

	id := uuid.NewV7()
	e.Playlists.Put(&playlistscontract.Playlist{
		Id:           id.String(),
		OwnerId:      owner.String(),
		ChannelId:    channel.String(),
		Title:        title,
		Description:  "A playlist",
		Kind:         playlistscontract.Kind_KIND_USER,
		Visibility:   playlistscontract.Visibility_VISIBILITY_PUBLIC,
		ItemCount:    3,
		ThumbnailUrl: "https://img.test/playlist/" + id.String(),
		UpdatedAt:    timestamppb.New(e.Clock.Now()),
	})
	Apply(
		t,
		e,
		playlistscontract.SubjectPlaylistChanged,
		&playlistscontract.PlaylistsPlaylistChanged{
			PlaylistId: id.String(), OwnerId: owner.String(),
			Change:     playlistscontract.Change_CHANGE_CREATED,
			Visibility: playlistscontract.Visibility_VISIBILITY_PUBLIC, OccurredAt: e.At(0),
		},
		e.Service.OnPlaylistChanged,
	)

	return id
}

// Indexed reports whether an entity has a document in the index.
func (e *Env) Indexed(t testing.TB, id uuid.UUID) bool {
	t.Helper()
	return e.Count(
		t,
		`select count(*) from search.documents where entity_id = $1`,
		id.String(),
	) == 1
}

// Count runs a count query.
func (e *Env) Count(t testing.TB, query string, args ...any) int {
	t.Helper()

	var n int
	require.NoError(t, e.DB.QueryRow(query, args...).Scan(&n))

	return n
}
