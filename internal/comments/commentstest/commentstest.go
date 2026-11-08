// Package commentstest holds what the comments module's tests share: a
// migrated database, fakes of the users and video ports, a reader for the
// outbox, and an authenticator that maps test tokens to callers.
package commentstest

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commentsmigrations "github.com/franco-grobler/streamy-backend/migrations/comments"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// NewDB returns a fresh database with the comments migrations applied,
// skipping t when no test server is configured.
func NewDB(t testing.TB) *pgtest.DB {
	t.Helper()

	db := pgtest.New(t)
	if _, err := migrate.Apply(t.Context(), db.DB, migrate.Module{
		Schema: "comments", FS: commentsmigrations.FS(),
	}); err != nil {
		t.Fatalf("commentstest: migrate: %v", err)
	}

	return db
}

// Unavailable is the error a remote port that cannot be reached returns.
var Unavailable = status.Error(codes.Unavailable, "the provider is unavailable")

// Users is a fake users port holding channels in memory.
type Users struct {
	// Embedded for the operations this module does not consume, such as
	// GetViewerPreferences: calling one panics.
	userscontract.Port

	mu       sync.Mutex
	channels map[string]*userscontract.Channel
	byUser   map[string]string

	getErr, forUserErr     error
	getCalls, forUserCalls int
	// batches records the size of each GetChannels call.
	batches []int
}

var _ userscontract.Port = (*Users)(nil)

// NewUsers returns an empty fake.
func NewUsers() *Users {
	return &Users{channels: map[string]*userscontract.Channel{}, byUser: map[string]string{}}
}

// Add creates a channel for user and returns its identifier.
func (u *Users) Add(user uuid.UUID, handle string) uuid.UUID {
	u.mu.Lock()
	defer u.mu.Unlock()

	id := uuid.NewV7()
	u.channels[id.String()] = &userscontract.Channel{
		Id: id.String(), UserId: user.String(), Handle: handle, Title: handle[1:],
		AvatarUrl: "https://cdn.test/" + id.String() + ".jpg",
	}
	u.byUser[user.String()] = id.String()

	return id
}

// SetErrs fails GetChannels and GetChannelForUser.
func (u *Users) SetErrs(get, forUser error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.getErr, u.forUserErr = get, forUser
}

// Calls returns how many times each operation was called.
func (u *Users) Calls() (get, forUser int) {
	u.mu.Lock()
	defer u.mu.Unlock()

	return u.getCalls, u.forUserCalls
}

// Batches returns the size of every GetChannels call so far.
func (u *Users) Batches() []int {
	u.mu.Lock()
	defer u.mu.Unlock()

	return append([]int(nil), u.batches...)
}

// GetChannels implements userscontract.Port.
func (u *Users) GetChannels(
	_ context.Context,
	req *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.getCalls++
	u.batches = append(u.batches, len(req.GetChannelIds()))
	if u.getErr != nil {
		return nil, u.getErr
	}

	out := &userscontract.GetChannelsResponse{Channels: map[string]*userscontract.Channel{}}
	for _, id := range req.GetChannelIds() {
		if c, ok := u.channels[id]; ok {
			out.Channels[id] = proto.CloneOf(c)
		}
	}

	return out, nil
}

// GetChannelByHandle implements userscontract.Port. comments never resolves
// a handle, so it answers that there is none.
func (u *Users) GetChannelByHandle(
	context.Context,
	*userscontract.GetChannelByHandleRequest,
) (*userscontract.GetChannelByHandleResponse, error) {
	return &userscontract.GetChannelByHandleResponse{}, nil
}

// GetChannelForUser implements userscontract.Port.
func (u *Users) GetChannelForUser(
	_ context.Context,
	req *userscontract.GetChannelForUserRequest,
) (*userscontract.GetChannelForUserResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.forUserCalls++
	if u.forUserErr != nil {
		return nil, u.forUserErr
	}

	id, ok := u.byUser[req.GetUserId()]
	if !ok {
		return &userscontract.GetChannelForUserResponse{}, nil
	}

	return &userscontract.GetChannelForUserResponse{Channel: proto.CloneOf(u.channels[id])}, nil
}

// Video is a fake video port. A video it holds is visible to everyone unless
// it is private, in which case only its owner may watch it.
type Video struct {
	mu     sync.Mutex
	videos map[string]*videocontract.Video
	owners map[string]string

	getErr, visibleErr     error
	getCalls, visibleCalls int
}

var _ videocontract.Port = (*Video)(nil)

// NewVideo returns an empty fake.
func NewVideo() *Video {
	return &Video{videos: map[string]*videocontract.Video{}, owners: map[string]string{}}
}

// Add publishes a public video on channel, owned by owner.
func (v *Video) Add(channel, owner uuid.UUID) uuid.UUID {
	return v.AddWith(channel, owner, videocontract.Visibility_VISIBILITY_PUBLIC)
}

// AddWith adds a video with the given visibility.
func (v *Video) AddWith(channel, owner uuid.UUID, visibility videocontract.Visibility) uuid.UUID {
	v.mu.Lock()
	defer v.mu.Unlock()

	id := uuid.NewV7()
	v.videos[id.String()] = &videocontract.Video{
		Id: id.String(), ChannelId: channel.String(),
		Status: videocontract.Status_STATUS_PUBLISHED, Visibility: visibility,
	}
	v.owners[id.String()] = owner.String()

	return id
}

// SetVisibility changes a video's visibility.
func (v *Video) SetVisibility(id uuid.UUID, visibility videocontract.Visibility) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.videos[id.String()].Visibility = visibility
}

// Remove deletes a video.
func (v *Video) Remove(id uuid.UUID) {
	v.mu.Lock()
	defer v.mu.Unlock()

	delete(v.videos, id.String())
}

// SetErrs fails GetVideos and IsVisibleTo.
func (v *Video) SetErrs(get, visible error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.getErr, v.visibleErr = get, visible
}

// GetVideos implements videocontract.Port.
func (v *Video) GetVideos(
	_ context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.getCalls++
	if v.getErr != nil {
		return nil, v.getErr
	}

	out := &videocontract.GetVideosResponse{Videos: map[string]*videocontract.Video{}}
	for _, id := range req.GetVideoIds() {
		if video, ok := v.videos[id]; ok {
			out.Videos[id] = proto.CloneOf(video)
		}
	}

	return out, nil
}

// IsVisibleTo implements videocontract.Port.
func (v *Video) IsVisibleTo(
	_ context.Context,
	req *videocontract.IsVisibleToRequest,
) (*videocontract.IsVisibleToResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.visibleCalls++
	if v.visibleErr != nil {
		return nil, v.visibleErr
	}

	out := &videocontract.IsVisibleToResponse{Visible: map[string]bool{}}
	for _, id := range req.GetVideoIds() {
		video, ok := v.videos[id]
		if !ok {
			continue
		}
		out.Visible[id] = video.GetVisibility() != videocontract.Visibility_VISIBILITY_PRIVATE ||
			v.owners[id] == req.GetViewerId()
	}

	return out, nil
}

// Event is one row of comments.outbox.
type Event struct {
	Subject string
	Payload []byte
}

// Events returns the events enqueued so far, oldest first.
func Events(t testing.TB, db *pgtest.DB) []Event {
	t.Helper()

	rows, err := db.QueryContext(
		t.Context(),
		`select subject, payload from comments.outbox order by id`,
	)
	if err != nil {
		t.Fatalf("commentstest: read outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var events []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Subject, &e.Payload); err != nil {
			t.Fatalf("commentstest: scan outbox: %v", err)
		}
		events = append(events, e)
	}

	return events
}

// Only returns the payloads of the events on subject, decoded.
func Only[T any, PT interface {
	*T
	proto.Message
}](t testing.TB, events []Event, subject string) []PT {
	t.Helper()

	var out []PT
	for _, e := range events {
		if e.Subject != subject {
			continue
		}
		p := PT(new(T))
		if err := proto.Unmarshal(e.Payload, p); err != nil {
			t.Fatalf("commentstest: decode %s: %v", subject, err)
		}
		out = append(out, p)
	}

	return out
}

// Authenticator accepts a token that is a user's UUID, and refuses anything
// else, so a test acts as a user by sending their identifier.
type Authenticator struct{}

// BearerAuth implements the generated Authenticator.
func (Authenticator) BearerAuth(
	ctx context.Context,
	_ *http.Request,
	token string,
) (context.Context, error) {
	id, err := uuid.Parse(token)
	if err != nil {
		return nil, apierr.Unauthorized("invalid token") //nolint:misspell // apierr's name
	}

	return authn.WithCaller(ctx, authn.Caller{UserID: id}), nil
}

// Verifier is the same rule as a pkg/authn Verifier, for building a real
// *authn.Authenticator.
type Verifier struct{}

// VerifyToken implements authn.Verifier.
func (Verifier) VerifyToken(token string) (*jwt.Claims, error) {
	if _, err := uuid.Parse(token); err != nil {
		return nil, errors.New("invalid token")
	}

	claims := &jwt.Claims{Type: jwt.Access}
	claims.Subject = token

	return claims, nil
}
