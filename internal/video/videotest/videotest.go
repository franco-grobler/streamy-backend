// Package videotest is the video module's test harness: fakes for the ports
// it consumes, a controllable clock, and an environment with a migrated
// database and a local object store served over HTTP, so that tests can PUT
// to the URLs the module pre-signs.
package videotest

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/franco-grobler/streamy-backend/internal/video"
	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/services"
	videomigrations "github.com/franco-grobler/streamy-backend/migrations/video"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// Users fakes the users port: GetChannelForUser answers from Channels, and
// GetViewerPreferences from the viewers set with Restrict and NoProfile.
type Users struct {
	userscontract.Port

	mu         sync.Mutex
	channels   map[uuid.UUID]uuid.UUID
	restricted map[uuid.UUID]bool
	noProfile  map[uuid.UUID]bool
	prefsCalls int
	// Err, when set, fails every call.
	Err error
	// PrefsErr, when set, fails GetViewerPreferences alone.
	PrefsErr error
}

// NewUsers returns an empty fake.
func NewUsers() *Users {
	return &Users{
		channels:   map[uuid.UUID]uuid.UUID{},
		restricted: map[uuid.UUID]bool{},
		noProfile:  map[uuid.UUID]bool{},
	}
}

// Restrict turns viewer's restricted mode on. Any other viewer has it off.
func (u *Users) Restrict(viewer uuid.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.restricted[viewer] = true
}

// NoProfile makes GetViewerPreferences leave viewer out, as users does for
// a viewer it holds no profile for.
func (u *Users) NoProfile(viewer uuid.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.noProfile[viewer] = true
}

// PrefsCalls is how many times GetViewerPreferences was called.
func (u *Users) PrefsCalls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.prefsCalls
}

// GetViewerPreferences implements users.Port.
func (u *Users) GetViewerPreferences(
	_ context.Context,
	req *userscontract.GetViewerPreferencesRequest,
) (*userscontract.GetViewerPreferencesResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.prefsCalls++

	switch {
	case u.Err != nil:
		return nil, u.Err
	case u.PrefsErr != nil:
		return nil, u.PrefsErr
	}

	res := &userscontract.GetViewerPreferencesResponse{
		Preferences: map[string]*userscontract.ViewerPreferences{},
	}
	for _, raw := range req.GetViewerIds() {
		id, err := uuid.Parse(raw)
		if err == nil && !u.noProfile[id] {
			res.Preferences[raw] = &userscontract.ViewerPreferences{
				RestrictedMode: u.restricted[id],
			}
		}
	}

	return res, nil
}

// Give records that user publishes as a new channel, and returns it.
func (u *Users) Give(user uuid.UUID) uuid.UUID {
	u.mu.Lock()
	defer u.mu.Unlock()

	channel := uuid.NewV7()
	u.channels[user] = channel

	return channel
}

// GetChannelForUser implements users.Port.
func (u *Users) GetChannelForUser(
	_ context.Context,
	req *userscontract.GetChannelForUserRequest,
) (*userscontract.GetChannelForUserResponse, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.Err != nil {
		return nil, u.Err
	}

	id, err := uuid.Parse(req.GetUserId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "user_id is not a UUID")
	}

	channel, ok := u.channels[id]
	if !ok {
		return &userscontract.GetChannelForUserResponse{}, nil
	}

	return &userscontract.GetChannelForUserResponse{Channel: &userscontract.Channel{
		Id:     channel.String(),
		UserId: id.String(),
	}}, nil
}

// Transcode fakes the transcode port's GetJobStatus.
type Transcode struct {
	transcodecontract.Port

	mu   sync.Mutex
	jobs map[string]*transcodecontract.JobStatus
	// Err, when set, fails every call.
	Err error
}

// NewTranscode returns a fake with no jobs.
func NewTranscode() *Transcode {
	return &Transcode{jobs: map[string]*transcodecontract.JobStatus{}}
}

// SetJob records the job GetJobStatus reports for a video.
func (f *Transcode) SetJob(videoID uuid.UUID, job *transcodecontract.JobStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs[videoID.String()] = job
}

// GetJobStatus implements transcode.Port.
func (f *Transcode) GetJobStatus(
	_ context.Context,
	req *transcodecontract.GetJobStatusRequest,
) (*transcodecontract.GetJobStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.Err != nil {
		return nil, f.Err
	}

	return &transcodecontract.GetJobStatusResponse{Job: f.jobs[req.GetVideoId()]}, nil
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

// Env is one test's video module surroundings.
type Env struct {
	DB        *pgtest.DB
	Store     *blob.Local
	StoreURL  string
	Users     *Users
	Transcode *Transcode
	Clock     *Clock
	Config    video.Config
	Service   *services.Service
}

// Migrations is the module's migration set.
func Migrations() migrate.Module {
	return migrate.Module{Schema: services.Schema, FS: videomigrations.FS()}
}

// TestConfig uses four-byte parts, so a test file of a few bytes has
// several.
func TestConfig() video.Config {
	var c video.Config
	c.Upload.PartSize = 4

	return c.WithDefaults()
}

// New builds an environment: a migrated database (skipping without one),
// a local store behind an HTTP server, fake ports, and the service.
func New(t testing.TB) *Env {
	t.Helper()

	db := pgtest.New(t)
	_, err := migrate.Apply(context.Background(), db.DB, Migrations())
	require.NoError(t, err)

	var handler http.Handler
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	store, err := blob.NewLocal(t.TempDir(), server.URL, []byte("test-secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	handler = store.Handler()

	e := &Env{
		DB:        db,
		Store:     store,
		StoreURL:  server.URL,
		Users:     NewUsers(),
		Transcode: NewTranscode(),
		// Now, not a fixed date: the database's now() and a module's own
		// sweeps run on the real clock, and a session stamped by a fixed
		// date expires once the real date passes it.
		Clock:  &Clock{t: time.Now().UTC().Truncate(time.Second)},
		Config: TestConfig(),
	}

	e.Service, err = services.New(db.DB, store,
		services.Ports{Users: e.Users, Transcode: e.Transcode}, e.Config,
		services.WithClock(e.Clock.Now))
	require.NoError(t, err)

	return e
}

// Draft creates a creator with a channel and a draft of size bytes, which
// is left uploading with its session open.
func (e *Env) Draft(
	t testing.TB,
	size int64,
) (owner uuid.UUID, v *models.Video, up *models.Upload) {
	t.Helper()

	owner = uuid.NewV7()
	e.Users.Give(owner)

	v, up, err := e.Service.CreateVideo(context.Background(), owner, models.NewVideo{
		Title:     "A video",
		Filename:  "video.mp4",
		SizeBytes: size,
	})
	require.NoError(t, err)

	return owner, v, up
}

// PutParts sends data to the session's pre-signed part URLs, as a client
// would, and returns the parts with the ETags the store answered with.
func (e *Env) PutParts(t testing.TB, up *models.Upload, data []byte) []models.Part {
	t.Helper()

	parts := make([]models.Part, 0, len(up.Presigned))
	for _, p := range up.Presigned {
		start := int64(p.Number-1) * up.PartSize
		end := min(start+up.PartSize, int64(len(data)))

		req, err := http.NewRequest(http.MethodPut, p.URL, bytes.NewReader(data[start:end]))
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode, "PUT part %d", p.Number)

		parts = append(parts, models.Part{Number: p.Number, ETag: res.Header.Get("ETag")})
	}

	return parts
}

// Uploaded drives a draft through a complete upload, leaving it uploaded.
func (e *Env) Uploaded(t testing.TB) (owner uuid.UUID, v *models.Video) {
	t.Helper()

	data := []byte("0123456789")
	owner, _, up := e.Draft(t, int64(len(data)))
	parts := e.PutParts(t, up, data)

	v, _, err := e.Service.CompleteUpload(context.Background(), up.ID, parts)
	require.NoError(t, err)

	return owner, v
}

// Ready drives a draft to ready, by way of a completed upload and a
// completed encode.
func (e *Env) Ready(t testing.TB) (owner uuid.UUID, v *models.Video) {
	t.Helper()

	owner, v = e.Uploaded(t)
	Apply(t, e, transcodecontract.SubjectJobCompleted, &transcodecontract.TranscodeJobCompleted{
		JobId: uuid.NewV7().String(), VideoId: v.ID.String(), DurationSeconds: 42,
	}, e.Service.OnJobCompleted)

	v, err := e.Service.GetVideo(context.Background(), v.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusReady, v.Status)

	return owner, v
}

// Published drives a draft all the way to published and public.
func (e *Env) Published(t testing.TB) (owner uuid.UUID, v *models.Video) {
	t.Helper()

	owner, v = e.Ready(t)
	v, err := e.Service.PublishVideo(context.Background(), v.ID, models.PublishRequest{})
	require.NoError(t, err)
	require.Equal(t, models.StatusPublished, v.Status)

	return owner, v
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

	rows, err := e.DB.Query(`select subject, payload from video.outbox order by id`)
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
