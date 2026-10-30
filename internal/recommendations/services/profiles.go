package services

import (
	"context"
	"sync"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
)

// Profiles serves the ranking profiles. The weights are configuration and
// are written to the database the first time they are needed; which profile
// is active is the database's, so every replica ranks with the same one.
type Profiles struct {
	store  models.ProfileStore
	config recommendations.Config

	mu     sync.Mutex
	synced bool
}

// NewProfiles returns the profile service.
func NewProfiles(store models.ProfileStore, config recommendations.Config) *Profiles {
	return &Profiles{store: store, config: config}
}

// FromConfig converts a configured profile.
func FromConfig(p recommendations.Profile) models.Profile {
	return models.Profile{
		Name:        p.Name,
		Description: p.Description,
		Weights: models.Weights{
			Recency:          p.Weights.Recency,
			Popularity:       p.Weights.Popularity,
			Affinity:         p.Weights.Affinity,
			Covisitation:     p.Weights.Covisitation,
			DiversityPenalty: p.Weights.DiversityPenalty,
		},
		CandidatePoolSize: p.CandidatePoolSize,
	}
}

// Sync writes the configured profiles, once per process unless it fails.
func (p *Profiles) Sync(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.synced {
		return nil
	}
	list := make([]models.Profile, len(p.config.Profiles))
	for i, c := range p.config.Profiles {
		list[i] = FromConfig(c)
	}
	if err := p.store.SyncProfiles(ctx, list, p.config.ActiveProfile); err != nil {
		return err
	}
	p.synced = true

	return nil
}

// List returns every profile.
func (p *Profiles) List(ctx context.Context) ([]models.Profile, error) {
	if err := p.Sync(ctx); err != nil {
		return nil, err
	}

	return p.store.Profiles(ctx)
}

// Active returns the active profile.
func (p *Profiles) Active(ctx context.Context) (*models.Profile, error) {
	list, err := p.List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Active {
			return &list[i], nil
		}
	}
	// Sync always leaves one active; this is a database edited by hand.
	c, _ := p.config.Profile(p.config.ActiveProfile)
	fallback := FromConfig(c)

	return &fallback, nil
}

// Activate switches the active profile.
func (p *Profiles) Activate(ctx context.Context, name string) (*models.Profile, error) {
	if err := p.Sync(ctx); err != nil {
		return nil, err
	}

	return p.store.ActivateProfile(ctx, name)
}
