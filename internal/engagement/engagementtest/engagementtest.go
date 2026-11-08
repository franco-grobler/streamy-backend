// Package engagementtest holds what the engagement module's tests share: a
// migrated database, fakes of the video and users ports, a reader for the
// outbox, and an authenticator that maps test tokens to callers.
package engagementtest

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

	engagementmigrations "github.com/franco-grobler/streamy-backend/migrations/engagement"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// NewDB returns a fresh database with the engagement migrations applied,
// skipping t when no test server is configured.
func NewDB(t testing.TB) *pgtest.DB {
	t.Helper()

	db := pgtest.New(t)
	if _, err := migrate.Apply(t.Context(), db.DB, migrate.Module{
		Schema: "engagement", FS: engagementmigrations.FS(),
	}); err != nil {
		t.Fatalf("engagementtest: migrate: %v", err)
	}

	return db
}

// Video is a fake video port. A video it holds is visible to everyone unless
// it is private, in which case only its owner, the viewer named in Owners,
// may watch it.
type Video struct {
	mu sync.Mutex

	videos map[string]*videocontract.Video
	owners map[string]string

	// GetErr fails every GetVideos, and VisibleErr every IsVisibleTo.
	GetErr     error
	VisibleErr error

	// GetCalls and VisibleCalls count the calls made.
	GetCalls     int
	VisibleCalls int
}

var _ videocontract.Port = (*Video)(nil)

// NewVideo returns an empty fake.
func NewVideo() *Video {
	return &Video{videos: map[string]*videocontract.Video{}, owners: map[string]string{}}
}

// Add publishes a public video on channel and returns its identifier.
func (v *Video) Add(channel uuid.UUID) uuid.UUID {
	return v.AddWith(channel, uuid.Nil(), videocontract.Visibility_VISIBILITY_PUBLIC)
}

// AddWith adds a video with the given owner and visibility.
func (v *Video) AddWith(channel, owner uuid.UUID, visibility videocontract.Visibility) uuid.UUID {
	v.mu.Lock()
	defer v.mu.Unlock()

	id := uuid.NewV7()
	v.videos[id.String()] = &videocontract.Video{
		Id:         id.String(),
		ChannelId:  channel.String(),
		Status:     videocontract.Status_STATUS_PUBLISHED,
		Visibility: visibility,
	}
	v.owners[id.String()] = owner.String()

	return id
}

// Put stores a video as given, owned by owner: one whose fields a test sets
// itself.
func (v *Video) Put(video *videocontract.Video, owner uuid.UUID) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.videos[video.GetId()] = proto.CloneOf(video)
	v.owners[video.GetId()] = owner.String()
}

// Remove deletes a video, as video.deleted announces.
func (v *Video) Remove(id uuid.UUID) {
	v.mu.Lock()
	defer v.mu.Unlock()

	delete(v.videos, id.String())
}

// SetErrs sets both failures under the lock, for tests that flip them while
// the module runs.
func (v *Video) SetErrs(get, visible error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.GetErr, v.VisibleErr = get, visible
}

// Calls returns the call counts.
func (v *Video) Calls() (get, visible int) {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.GetCalls, v.VisibleCalls
}

// GetVideos implements videocontract.Port.
func (v *Video) GetVideos(
	_ context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.GetCalls++
	if v.GetErr != nil {
		return nil, v.GetErr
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

	v.VisibleCalls++
	if v.VisibleErr != nil {
		return nil, v.VisibleErr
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

// Users is a fake users port holding the channels it was given.
type Users struct {
	mu sync.Mutex

	channels map[string]*userscontract.Channel

	// GetErr fails every GetChannels.
	GetErr error
	// GetCalls counts the GetChannels calls made, and Asked holds the
	// identifiers the last one named.
	GetCalls int
	Asked    []string
}

var _ userscontract.Port = (*Users)(nil)

// NewUsers returns an empty fake.
func NewUsers() *Users {
	return &Users{channels: map[string]*userscontract.Channel{}}
}

// Add creates a channel with the given title, a handle derived from it, and
// an avatar, and returns its identifier.
func (u *Users) Add(title string) uuid.UUID {
	id := uuid.NewV7()
	u.Put(&userscontract.Channel{
		Id:        id.String(),
		Handle:    "@" + title,
		Title:     title,
		AvatarUrl: "https://img.example/" + title + ".png",
	})

	return id
}

// Put stores a channel as given.
func (u *Users) Put(c *userscontract.Channel) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.channels[c.GetId()] = proto.CloneOf(c)
}

// Remove deletes a channel, as an account deletion does.
func (u *Users) Remove(id uuid.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()

	delete(u.channels, id.String())
}

// SetErr sets the failure under the lock.
func (u *Users) SetErr(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.GetErr = err
}

// Calls returns the GetChannels call count and the identifiers the last call
// asked for.
func (u *Users) Calls() (int, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()

	return u.GetCalls, u.Asked
}

// GetChannels implements userscontract.Port.
func (u *Users) GetChannels(
	_ context.Context,
	req *userscontract.GetChannelsRequest,
) (*userscontract.GetChannelsResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.GetCalls++
	u.Asked = req.GetChannelIds()
	if u.GetErr != nil {
		return nil, u.GetErr
	}

	out := &userscontract.GetChannelsResponse{Channels: map[string]*userscontract.Channel{}}
	for _, id := range req.GetChannelIds() {
		if c, ok := u.channels[id]; ok {
			out.Channels[id] = proto.CloneOf(c)
		}
	}

	return out, nil
}

// GetChannelByHandle implements userscontract.Port; engagement never calls it.
func (u *Users) GetChannelByHandle(
	context.Context,
	*userscontract.GetChannelByHandleRequest,
) (*userscontract.GetChannelByHandleResponse, error) {
	return nil, status.Error(codes.Unimplemented, "engagement does not look up handles")
}

// GetChannelForUser implements userscontract.Port; engagement never calls it.
func (u *Users) GetChannelForUser(
	context.Context,
	*userscontract.GetChannelForUserRequest,
) (*userscontract.GetChannelForUserResponse, error) {
	return nil, status.Error(codes.Unimplemented, "engagement does not look up owners")
}

// GetViewerPreferences implements userscontract.Port; engagement never calls
// it.
func (u *Users) GetViewerPreferences(
	context.Context,
	*userscontract.GetViewerPreferencesRequest,
) (*userscontract.GetViewerPreferencesResponse, error) {
	return nil, status.Error(codes.Unimplemented, "engagement does not read preferences")
}

// Unavailable is the error a remote port that cannot be reached returns.
var Unavailable = status.Error(codes.Unavailable, "the provider is unavailable")

// Event is one row of engagement.outbox.
type Event struct {
	Subject string
	Payload []byte
}

// Events returns the events enqueued so far, oldest first.
func Events(t testing.TB, db *pgtest.DB) []Event {
	t.Helper()

	rows, err := db.QueryContext(
		t.Context(),
		`select subject, payload from engagement.outbox order by id`,
	)
	if err != nil {
		t.Fatalf("engagementtest: read outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var events []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Subject, &e.Payload); err != nil {
			t.Fatalf("engagementtest: scan outbox: %v", err)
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
			t.Fatalf("engagementtest: decode %s: %v", subject, err)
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
