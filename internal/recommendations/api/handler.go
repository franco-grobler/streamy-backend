package api

import (
	"context"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
)

// SignalStore is what the viewer-facing endpoints need of the store.
type SignalStore interface {
	Signals(
		ctx context.Context,
		viewers []uuid.UUID,
		now time.Time,
	) (map[uuid.UUID]*models.Signals, error)
	ResetSignals(ctx context.Context, viewer uuid.UUID, now time.Time) error
	Snapshot(
		ctx context.Context,
		region string,
		category *uuid.UUID,
	) (*models.TrendingSnapshot, error)
}

// Explainer explains a score.
type Explainer interface {
	Explain(ctx context.Context, video uuid.UUID, viewer *uuid.UUID) (*services.Explanation, error)
}

// ProfileService serves the ranking profiles.
type ProfileService interface {
	List(ctx context.Context) ([]models.Profile, error)
	Activate(ctx context.Context, name string) (*models.Profile, error)
}

// Scheduler queues a rebuild.
type Scheduler interface {
	Enqueue(ctx context.Context, kind models.JobKind, region string) (*models.Job, error)
}

// Service implements Handler: the transparency a viewer is owed about their
// own model, and the controls an experiment needs. Feeds are not served
// here; feed reaches the ranking through the port.
type Service struct {
	config    recommendations.Config
	explainer Explainer
	profiles  ProfileService
	store     SignalStore
	scheduler Scheduler
	now       func() time.Time
}

var _ Handler = (*Service)(nil)

// NewService returns the handler.
func NewService(
	config recommendations.Config,
	explainer Explainer,
	profiles ProfileService,
	store SignalStore,
	scheduler Scheduler,
	now func() time.Time,
) *Service {
	return &Service{
		config: config, explainer: explainer, profiles: profiles, store: store,
		scheduler: scheduler, now: now,
	}
}

// operator returns the 401 or 403 for a caller who is not an operator.
// Operators are named in configuration: auth mints claims and does not
// interpret them.
func (s *Service) operator(ctx context.Context) error {
	caller, err := authn.Require(ctx)
	if err != nil {
		return err
	}
	if !s.config.IsOperator(caller.UserID) {
		return apierr.Forbidden("this endpoint is for operators")
	}

	return nil
}

func (s *Service) affinities(
	list []models.Affinity,
	category bool,
) []GetOwnSignalsResponseCategoriesItem {
	out := make([]GetOwnSignalsResponseCategoriesItem, len(list))
	for i, a := range list {
		item := GetOwnSignalsResponseCategoriesItem{
			Weight:     float32(a.Weight),
			LastSeenAt: optional.Some(a.LastSeenAt.UTC()),
		}
		if category {
			item.CategoryID = optional.Some(a.ID)
			if c, ok := s.config.Category(a.ID); ok {
				item.Label = optional.Some(c.Label)
			}
		} else {
			// Channel names are users'; this module holds no content.
			item.ChannelID = optional.Some(a.ID)
		}
		out[i] = item
	}

	return out
}

func (s *Service) signals(ctx context.Context, viewer uuid.UUID) (*GetOwnSignalsResponse, error) {
	all, err := s.store.Signals(ctx, []uuid.UUID{viewer}, s.now())
	if err != nil {
		return nil, err
	}
	sig := all[viewer]
	resp := &GetOwnSignalsResponse{
		Cold:       sig.Cold(),
		Categories: optional.Some(s.affinities(sig.Categories, true)),
		Channels:   optional.Some(s.affinities(sig.Channels, false)),
	}
	if sig.Region != "" {
		resp.Region = optional.Some(sig.Region)
	}
	if sig.UpdatedAt != nil {
		resp.UpdatedAt = optional.Some(sig.UpdatedAt.UTC())
	}

	return resp, nil
}

// GetOwnSignals implements Handler: the same signals the ranking reads.
func (s *Service) GetOwnSignals(
	ctx context.Context,
	_ GetOwnSignalsRequest,
) (*GetOwnSignalsResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	return s.signals(ctx, caller.UserID)
}

// ResetOwnSignals implements Handler. The reset is synchronous, so the next
// page is ranked cold; suppressions are kept.
func (s *Service) ResetOwnSignals(
	ctx context.Context, _ ResetOwnSignalsRequest,
) (*GetOwnSignalsResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.store.ResetSignals(ctx, caller.UserID, s.now()); err != nil {
		return nil, err
	}

	return s.signals(ctx, caller.UserID)
}

// GetTrendingSnapshot implements Handler.
func (s *Service) GetTrendingSnapshot(
	ctx context.Context, req GetTrendingSnapshotRequest,
) (*GetTrendingSnapshotResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}
	var category *uuid.UUID
	if c, ok := req.Query.CategoryID.Get(); ok {
		category = &c
	}
	snap, err := s.store.Snapshot(ctx, strings.ToUpper(req.Query.Region), category)
	if errors.Is(err, models.ErrNotFound) {
		return nil, apierr.NotFound("trending snapshot", req.Query.Region)
	}
	if err != nil {
		return nil, err
	}

	resp := &GetTrendingSnapshotResponse{
		Region:     snap.Region,
		ComputedAt: snap.ComputedAt.UTC(),
		Items:      make([]GetTrendingSnapshotResponseItemsItem, len(snap.Items)),
	}
	if category != nil {
		resp.CategoryID = optional.Some(*category)
	}
	for i, e := range snap.Items {
		resp.Items[i] = GetTrendingSnapshotResponseItemsItem{
			VideoID: e.VideoID, Rank: int32(e.Rank), //nolint:gosec // Bounded by trending.size.
			Score: float32(e.Score), Velocity: optional.Some(float32(e.Velocity)),
		}
	}

	return resp, nil
}

func profileResponse(p *models.Profile) SetActiveRankingProfileResponse {
	w := p.Weights
	resp := SetActiveRankingProfileResponse{
		Name:   p.Name,
		Active: p.Active,
		Weights: SetActiveRankingProfileResponseWeights{
			Recency:          optional.Some(float32(w.Recency)),
			Popularity:       optional.Some(float32(w.Popularity)),
			Affinity:         optional.Some(float32(w.Affinity)),
			Covisitation:     optional.Some(float32(w.Covisitation)),
			DiversityPenalty: optional.Some(float32(w.DiversityPenalty)),
		},
		CandidatePoolSize: optional.Some(
			int32(p.CandidatePoolSize),
		), //nolint:gosec // Configuration.
	}
	resp.CreatedAt, resp.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	if p.Description != "" {
		resp.Description = optional.Some(p.Description)
	}

	return resp
}

// ListRankingProfiles implements Handler.
func (s *Service) ListRankingProfiles(
	ctx context.Context, _ ListRankingProfilesRequest,
) (*ListRankingProfilesResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}
	list, err := s.profiles.List(ctx)
	if err != nil {
		return nil, err
	}
	resp := &ListRankingProfilesResponse{Items: make([]SetActiveRankingProfileResponse, len(list))}
	for i := range list {
		resp.Items[i] = profileResponse(&list[i])
	}

	return resp, nil
}

// SetActiveRankingProfile implements Handler: how an experiment changes
// arms without a deployment.
func (s *Service) SetActiveRankingProfile(
	ctx context.Context, req SetActiveRankingProfileRequest,
) (*SetActiveRankingProfileResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}
	p, err := s.profiles.Activate(ctx, req.Body.Name)
	if errors.Is(err, models.ErrNotFound) {
		return nil, apierr.NotFound("ranking profile", req.Body.Name)
	}
	if err != nil {
		return nil, err
	}
	resp := profileResponse(p)

	return &resp, nil
}

func jobResponse(j *models.Job) *RecomputeResponse {
	resp := &RecomputeResponse{
		ID:    j.ID,
		Job:   RecomputeResponseJob(j.Kind),
		State: RecomputeResponseState(j.State),
	}
	if j.LeaseExpiresAt != nil {
		resp.LeaseExpiresAt = optional.Some(j.LeaseExpiresAt.UTC())
	}
	if j.RowsWritten != nil {
		resp.RowsWritten = optional.Some(*j.RowsWritten)
	}
	if j.StartedAt != nil {
		resp.StartedAt = optional.Some(j.StartedAt.UTC())
	}
	if j.CompletedAt != nil {
		resp.CompletedAt = optional.Some(j.CompletedAt.UTC())
	}
	if j.FailureReason != "" {
		resp.FailureReason = optional.Some(j.FailureReason)
	}

	return resp
}

// Recompute implements Handler. A rebuild already pending is a 409 naming
// it: only one instance of a rebuild runs at a time.
func (s *Service) Recompute(ctx context.Context, req RecomputeRequest) (*RecomputeResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}
	region, _ := req.Body.Region.Get()
	job, err := s.scheduler.Enqueue(ctx, models.JobKind(req.Body.Job), strings.ToUpper(region))
	if errors.Is(err, models.ErrJobActive) {
		pending := jobResponse(job)

		return nil, apierr.Conflict("a %s rebuild is already %s", job.Kind, job.State).
			WithExtra("id", pending.ID).
			WithExtra("job", pending.Job).
			WithExtra("state", pending.State)
	}
	if err != nil {
		return nil, err
	}

	return jobResponse(job), nil
}

// Explain implements Handler.
func (s *Service) Explain(ctx context.Context, req ExplainRequest) (*ExplainResponse, error) {
	if err := s.operator(ctx); err != nil {
		return nil, err
	}
	var viewer *uuid.UUID
	if v, ok := req.Query.ViewerID.Get(); ok {
		viewer = &v
	}
	ex, err := s.explainer.Explain(ctx, req.Query.VideoID, viewer)
	if errors.Is(err, models.ErrNotFound) {
		return nil, apierr.NotFound("video in the candidate pool", req.Query.VideoID)
	}
	if err != nil {
		return nil, err
	}

	resp := &ExplainResponse{
		VideoID:        ex.VideoID,
		Score:          float32(ex.Score),
		Profile:        ex.Profile,
		Suppressed:     optional.Some(ex.Suppressed),
		AlreadyWatched: optional.Some(ex.AlreadyWatched),
		Cold:           optional.Some(ex.Cold),
	}
	if ex.ViewerID != nil && !ex.Cold {
		resp.ViewerID = optional.Some(*ex.ViewerID)
	}
	sources := make([]ExplainResponseSourcesItem, len(ex.Sources))
	for i, src := range ex.Sources {
		sources[i] = ExplainResponseSourcesItem(src.String())
	}
	resp.Sources = optional.Some(sources)

	c, w := ex.Components, ex.Weights
	resp.Components = optional.Some([]ExplainResponseComponentsItem{
		component(ExplainResponseComponentsItemNameRecency, c.Recency, w.Recency),
		component(ExplainResponseComponentsItemNamePopularity, c.Popularity, w.Popularity),
		component(ExplainResponseComponentsItemNameAffinity, c.Affinity, w.Affinity),
		component(ExplainResponseComponentsItemNameCovisitation, c.Covisitation, w.Covisitation),
		component(ExplainResponseComponentsItemNameDiversity, c.Diversity, w.DiversityPenalty),
	})

	return resp, nil
}

func component(
	name ExplainResponseComponentsItemName,
	raw, weight float64,
) ExplainResponseComponentsItem {
	return ExplainResponseComponentsItem{
		Name: name, Raw: float32(raw), Weighted: float32(raw * weight),
	}
}
