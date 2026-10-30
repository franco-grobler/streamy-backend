package services

import (
	"context"
	"errors"
	"sync"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/playback"
	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

func testConfig() playback.Config {
	c := playback.Config{PublicBaseURL: "http://api.test/"}
	c.Heartbeat.MaxBatch = 3
	c.Sessions.ResumeInterval = time.Hour
	c.ApplyDefaults()

	return c
}

// clock is a settable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// memoryStore is a models.Store in memory.
type memoryStore struct {
	mu        sync.Mutex
	batches   []models.Batch
	sessions  map[uuid.UUID]models.SessionRecord
	positions map[[2]uuid.UUID]models.ResumePosition
	writeErr  error
	closed    int
	// sessionErr fails Session; sessionReads counts its calls.
	sessionErr   error
	sessionReads int
}

func newMemoryStore() *memoryStore {
	return &memoryStore{
		sessions:  map[uuid.UUID]models.SessionRecord{},
		positions: map[[2]uuid.UUID]models.ResumePosition{},
	}
}

func (m *memoryStore) Write(
	_ context.Context,
	b models.Batch,
	maxBatch int,
	_ time.Duration,
) ([]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writeErr != nil {
		return nil, m.writeErr
	}
	m.batches = append(m.batches, b)
	for _, s := range b.Sessions {
		m.sessions[s.ID] = s
	}
	for _, p := range b.Positions {
		m.positions[[2]uuid.UUID{p.ViewerID, p.VideoID}] = p
	}
	var sizes []int
	for n := len(b.Heartbeats); n > 0; n -= maxBatch {
		sizes = append(sizes, min(n, maxBatch))
	}

	return sizes, nil
}

func (m *memoryStore) Session(_ context.Context, id uuid.UUID) (*models.SessionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionReads++
	if m.sessionErr != nil {
		return nil, m.sessionErr
	}
	s, ok := m.sessions[id]
	if !ok {
		return nil, models.ErrNotFound
	}

	return &s, nil
}

func (m *memoryStore) Position(
	_ context.Context,
	viewer, video uuid.UUID,
) (*models.ResumePosition, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.positions[[2]uuid.UUID{viewer, video}]
	if !ok {
		return nil, models.ErrNotFound
	}

	return &p, nil
}

func (m *memoryStore) SetPosition(
	ctx context.Context,
	p models.ResumePosition,
) (*models.ResumePosition, error) {
	m.mu.Lock()
	m.positions[[2]uuid.UUID{p.ViewerID, p.VideoID}] = p
	m.mu.Unlock()

	return m.Position(ctx, p.ViewerID, p.VideoID)
}

func (m *memoryStore) CloseSilent(context.Context, time.Time) (int64, error) {
	m.mu.Lock()
	m.closed++
	m.mu.Unlock()

	return 0, nil
}

func (m *memoryStore) all() models.Batch {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out models.Batch
	for _, b := range m.batches {
		out.Sessions = append(out.Sessions, b.Sessions...)
		out.Positions = append(out.Positions, b.Positions...)
		out.Started = append(out.Started, b.Started...)
		out.Heartbeats = append(out.Heartbeats, b.Heartbeats...)
		out.Views = append(out.Views, b.Views...)
	}

	return out
}

// fakeVideo is the video port.
type fakeVideo struct {
	mu          sync.Mutex
	videos      map[string]*videocontract.Video
	visible     map[string]bool
	err         error
	metadataErr error
	checks      int
	lookups     int
}

func newFakeVideo() *fakeVideo {
	return &fakeVideo{videos: map[string]*videocontract.Video{}, visible: map[string]bool{}}
}

func (f *fakeVideo) add(
	id uuid.UUID,
	visibility videocontract.Visibility,
	visible bool,
	duration int32,
) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.videos[id.String()] = &videocontract.Video{
		Id: id.String(), ChannelId: uuid.NewV7().String(), Title: "A video",
		Visibility: visibility, DurationSeconds: duration,
	}
	f.visible[id.String()] = visible
}

func (f *fakeVideo) GetVideos(
	_ context.Context,
	req *videocontract.GetVideosRequest,
) (*videocontract.GetVideosResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if f.metadataErr != nil {
		return nil, f.metadataErr
	}
	out := map[string]*videocontract.Video{}
	for _, id := range req.GetVideoIds() {
		if v, ok := f.videos[id]; ok {
			out[id] = v
		}
	}

	return &videocontract.GetVideosResponse{Videos: out}, nil
}

func (f *fakeVideo) IsVisibleTo(
	_ context.Context,
	req *videocontract.IsVisibleToRequest,
) (*videocontract.IsVisibleToResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks++
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]bool{}
	for _, id := range req.GetVideoIds() {
		if f.visible[id] {
			out[id] = true
		}
	}

	return &videocontract.IsVisibleToResponse{Visible: out}, nil
}

func (f *fakeVideo) setVisible(id uuid.UUID, v bool) {
	f.mu.Lock()
	f.visible[id.String()] = v
	f.mu.Unlock()
}

// fakeTranscode is the transcode port.
type fakeTranscode struct {
	mu    sync.Mutex
	sets  map[string]*transcodecontract.GetRenditionsResponse
	err   error
	calls int
}

func (f *fakeTranscode) GetJobStatus(
	context.Context,
	*transcodecontract.GetJobStatusRequest,
) (*transcodecontract.GetJobStatusResponse, error) {
	return nil, errors.New("not used by playback")
}

func (f *fakeTranscode) GetRenditions(
	_ context.Context,
	req *transcodecontract.GetRenditionsRequest,
) (*transcodecontract.GetRenditionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if s, ok := f.sets[req.GetVideoId()]; ok {
		return s, nil
	}

	return &transcodecontract.GetRenditionsResponse{}, nil
}

func renditionSet(videoID uuid.UUID, job string) *transcodecontract.GetRenditionsResponse {
	vid := videoID.String()

	return &transcodecontract.GetRenditionsResponse{
		JobId:           job,
		HlsManifestKey:  "renditions/" + vid + "/master.m3u8",
		DashManifestKey: "renditions/" + vid + "/manifest.mpd",
		Renditions: []*transcodecontract.Rendition{
			{
				Profile:         "240p",
				Width:           426,
				Height:          240,
				BitrateBps:      400_000,
				VideoCodec:      "h264",
				AudioCodec:      "aac",
				ObjectKey:       "renditions/" + vid + "/240p/manifest.m3u8",
				DurationSeconds: 10,
			},
			{
				Profile:         "720p",
				Width:           1280,
				Height:          720,
				BitrateBps:      2_800_000,
				VideoCodec:      "h264",
				ObjectKey:       "renditions/" + vid + "/720p/manifest.m3u8",
				DurationSeconds: 10,
			},
		},
	}
}

// failingLive is a live store that fails every operation with err, except
// Seed, which fails with seedErr.
type failingLive struct{ err, seedErr error }

func (f failingLive) Open(context.Context, models.LiveSession) error { return f.err }

func (f failingLive) Seed(context.Context, models.LiveSession) (bool, error) {
	return f.seedErr == nil, f.seedErr
}

func (f failingLive) Heartbeat(context.Context, uuid.UUID, models.Beat) (models.BeatResult, error) {
	return models.BeatResult{}, f.err
}

func (f failingLive) End(context.Context, uuid.UUID, time.Time) (models.Claim, error) {
	return models.Claim{}, f.err
}

func (f failingLive) Claim(context.Context, time.Time, int) ([]models.Claim, error) {
	return nil, f.err
}

func (f failingLive) Restore(context.Context, []models.Claim, time.Time) error { return f.err }

func (f failingLive) Sweep(
	context.Context,
	time.Time,
	time.Time,
	int,
) ([]models.SessionRecord, error) {
	return nil, f.err
}

func (f failingLive) EndVideo(
	context.Context,
	uuid.UUID,
	time.Time,
) ([]models.SessionRecord, error) {
	return nil, f.err
}

func (f failingLive) ForgetVideo(context.Context, uuid.UUID) (int, error)  { return 0, f.err }
func (f failingLive) ForgetViewer(context.Context, uuid.UUID) (int, error) { return 0, f.err }

// restoreFails is a live store whose Restore fails.
type restoreFails struct{ models.LiveSessions }

func (restoreFails) Restore(context.Context, []models.Claim, time.Time) error {
	return errors.New("restore failed")
}
