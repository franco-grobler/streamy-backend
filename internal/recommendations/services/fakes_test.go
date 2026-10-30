package services

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

// clock is a fixed, settable time.
var epoch = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

func fixed(at time.Time) func() time.Time { return func() time.Time { return at } }

func testConfig() recommendations.Config {
	c := recommendations.Config{
		Categories: []recommendations.Category{
			{ID: music.String(), Label: "Music", Keywords: []string{"song", "concert"}},
			{ID: gaming.String(), Label: "Gaming", Keywords: []string{"minecraft", "speedrun"}},
		},
	}
	c.ApplyDefaults()

	return c
}

var (
	music  = uuid.MustParse("01928000-0000-7000-8000-000000000003")
	gaming = uuid.MustParse("01928000-0000-7000-8000-000000000007")
)

// reader is a fake RankingReader over in-memory lists.
type reader struct {
	mu sync.Mutex

	signals       map[uuid.UUID]*models.Signals
	items         map[uuid.UUID]models.Item
	subscriptions []models.Item
	trending      map[string][]models.Candidate
	affinity      []models.Item
	fresh         []models.Item
	covisited     map[uuid.UUID][]models.Candidate
	filter        models.Filter

	err        error
	signalsErr error
	delay      time.Duration
	calls      map[string]int
	lastArgs   map[string][]any
}

func newReader() *reader {
	return &reader{
		signals:   map[uuid.UUID]*models.Signals{},
		items:     map[uuid.UUID]models.Item{},
		trending:  map[string][]models.Candidate{},
		covisited: map[uuid.UUID][]models.Candidate{},
		calls:     map[string]int{},
		lastArgs:  map[string][]any{},
		filter: models.Filter{
			SuppressedVideos:   map[uuid.UUID]bool{},
			SuppressedChannels: map[uuid.UUID]bool{},
			Watched:            map[uuid.UUID]bool{},
		},
	}
}

func (r *reader) record(name string, args ...any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[name]++
	r.lastArgs[name] = args

	return r.err
}

func (r *reader) Signals(
	ctx context.Context,
	viewers []uuid.UUID,
	_ time.Time,
) (map[uuid.UUID]*models.Signals, error) {
	if r.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(r.delay):
		}
	}
	if err := r.record("Signals"); err != nil {
		return nil, err
	}
	if r.signalsErr != nil {
		return nil, r.signalsErr
	}
	out := map[uuid.UUID]*models.Signals{}
	for _, v := range viewers {
		if s, ok := r.signals[v]; ok {
			out[v] = s
		} else {
			out[v] = &models.Signals{ViewerID: v}
		}
	}

	return out, nil
}

func (r *reader) Item(_ context.Context, id uuid.UUID) (*models.Item, error) {
	if err := r.record("Item"); err != nil {
		return nil, err
	}
	it, ok := r.items[id]
	if !ok {
		return nil, models.ErrNotFound
	}

	return &it, nil
}

func head[T any](list []T, n int) []T { return slices.Clone(list[:min(n, len(list))]) }

func (r *reader) SubscriptionCandidates(
	_ context.Context,
	_ uuid.UUID,
	since time.Time,
	limit int,
) ([]models.Item, error) {
	if err := r.record("SubscriptionCandidates", since); err != nil {
		return nil, err
	}

	return head(r.subscriptions, limit), nil
}

func (r *reader) TrendingCandidates(
	_ context.Context,
	region string,
	category *uuid.UUID,
	limit int,
) ([]models.Candidate, bool, error) {
	if err := r.record("TrendingCandidates", region, category); err != nil {
		return nil, false, err
	}
	key := region
	if category != nil {
		key += "/" + category.String()
	}
	list, ok := r.trending[key]

	return head(list, limit), ok, nil
}

func (r *reader) AffinityCandidates(
	_ context.Context,
	cats, chans []uuid.UUID,
	_ time.Time,
	limit int,
) ([]models.Item, error) {
	if err := r.record("AffinityCandidates", cats, chans); err != nil {
		return nil, err
	}

	return head(r.affinity, limit), nil
}

func (r *reader) FreshCandidates(
	_ context.Context,
	category *uuid.UUID,
	_ time.Time,
	limit int,
) ([]models.Item, error) {
	if err := r.record("FreshCandidates", category); err != nil {
		return nil, err
	}

	return head(r.fresh, limit), nil
}

func (r *reader) CovisitedCandidates(
	_ context.Context,
	seed uuid.UUID,
	limit int,
) ([]models.Candidate, error) {
	if err := r.record("CovisitedCandidates", seed); err != nil {
		return nil, err
	}

	return head(r.covisited[seed], limit), nil
}

func (r *reader) Filter(
	_ context.Context,
	_ uuid.UUID,
	_ []uuid.UUID,
	watched *time.Time,
) (models.Filter, error) {
	if err := r.record("Filter", watched); err != nil {
		return models.Filter{}, err
	}

	return r.filter, nil
}

// profileStore is a fake ProfileStore.
type profileStore struct {
	profiles []models.Profile
	syncs    int
	err      error
}

func (p *profileStore) SyncProfiles(
	_ context.Context,
	list []models.Profile,
	fallback string,
) error {
	p.syncs++
	if p.err != nil {
		return p.err
	}
	p.profiles = nil
	for _, x := range list {
		x.Active = x.Name == fallback
		p.profiles = append(p.profiles, x)
	}

	return nil
}

func (p *profileStore) Profiles(context.Context) ([]models.Profile, error) {
	return slices.Clone(p.profiles), p.err
}

func (p *profileStore) ActivateProfile(_ context.Context, name string) (*models.Profile, error) {
	var found *models.Profile
	for i := range p.profiles {
		p.profiles[i].Active = p.profiles[i].Name == name
		if p.profiles[i].Active {
			found = &p.profiles[i]
		}
	}
	if found == nil {
		return nil, models.ErrNotFound
	}

	return found, nil
}

// item makes a pool item.
func item(channel *uuid.UUID, category *uuid.UUID, age time.Duration, views int64) models.Item {
	return models.Item{
		VideoID: uuid.NewV7(), ChannelID: channel, CategoryID: category,
		PublishedAt: epoch.Add(-age), Views: views,
	}
}

func ptr[T any](v T) *T { return &v }

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
