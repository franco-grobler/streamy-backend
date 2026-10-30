package module

import (
	"context"
	"errors"
	"time"
	"uuid"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/services"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
)

// Port implements the published contract. Failures are gRPC status errors,
// as every port's are.
type Port struct {
	recommender *services.Recommender
	suggestions *services.Suggestions
	store       *services.Store
	now         func() time.Time
}

var _ contract.Port = Port{}

func parseOptional(field, raw string) (*uuid.UUID, error) {
	if raw == "" {
		return nil, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%s is not a UUID", field)
	}

	return &id, nil
}

func parseRequired(field, raw string) (uuid.UUID, error) {
	id, err := parseOptional(field, raw)
	if err != nil {
		return uuid.UUID{}, err
	}
	if id == nil {
		return uuid.UUID{}, status.Errorf(codes.InvalidArgument, "%s is required", field)
	}

	return *id, nil
}

// statusOf maps a service error onto a gRPC status.
func statusOf(err error) error {
	switch {
	case errors.Is(err, models.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, models.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	default:
		return status.Errorf(codes.Internal, "recommendations: %v", err)
	}
}

var surfaces = map[contract.Surface]models.Surface{
	contract.Surface_SURFACE_HOME:          models.SurfaceHome,
	contract.Surface_SURFACE_SUBSCRIPTIONS: models.SurfaceSubscriptions,
	contract.Surface_SURFACE_TRENDING:      models.SurfaceTrending,
	contract.Surface_SURFACE_RELATED:       models.SurfaceRelated,
}

// Recommend implements contract.Port: identifiers and scores, never content.
func (p Port) Recommend(
	ctx context.Context, req *contract.RecommendRequest,
) (*contract.RecommendResponse, error) {
	surface, ok := surfaces[req.GetSurface()]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "surface is required")
	}
	viewer, err := parseOptional("viewer_id", req.GetViewerId())
	if err != nil {
		return nil, err
	}
	seed, err := parseOptional("seed_video_id", req.GetSeedVideoId())
	if err != nil {
		return nil, err
	}
	if surface == models.SurfaceRelated && seed == nil {
		return nil, status.Error(codes.InvalidArgument, "seed_video_id is required for related")
	}
	category, err := parseOptional("category_id", req.GetCategoryId())
	if err != nil {
		return nil, err
	}

	page, err := p.recommender.Recommend(ctx, services.Request{
		Surface: surface, Viewer: viewer, Seed: seed, Region: req.GetRegion(),
		Category: category, Cursor: req.GetCursor(), Limit: int(req.GetLimit()),
	})
	if err != nil {
		return nil, statusOf(err)
	}

	resp := &contract.RecommendResponse{
		NextCursor:     page.NextCursor,
		ColdStart:      page.Cold,
		RankingProfile: page.Profile,
		Items:          make([]*contract.RankedItem, len(page.Items)),
	}
	for i, it := range page.Items {
		resp.Items[i] = &contract.RankedItem{
			VideoId: it.VideoID.String(),
			Score:   float32(it.Score),
			Source:  contract.CandidateSource(it.Source),
		}
	}

	return resp, nil
}

// RankSuggestions implements contract.Port.
func (p Port) RankSuggestions(
	ctx context.Context, req *contract.RankSuggestionsRequest,
) (*contract.RankSuggestionsResponse, error) {
	viewer, err := parseOptional("viewer_id", req.GetViewerId())
	if err != nil {
		return nil, err
	}
	if viewer == nil {
		return &contract.RankSuggestionsResponse{Terms: req.GetTerms()}, nil
	}

	return &contract.RankSuggestionsResponse{
		Terms: p.suggestions.Rank(ctx, *viewer, req.GetTerms()),
	}, nil
}

// GetViewerSignals implements contract.Port, batched: a fan-out page of
// viewers is one call. An identifier that is not a UUID is left out, which
// the contract reads as "could not be read".
func (p Port) GetViewerSignals(
	ctx context.Context, req *contract.GetViewerSignalsRequest,
) (*contract.GetViewerSignalsResponse, error) {
	ids := make([]uuid.UUID, 0, len(req.GetViewerIds()))
	for _, raw := range req.GetViewerIds() {
		if id, err := uuid.Parse(raw); err == nil {
			ids = append(ids, id)
		}
	}
	all, err := p.store.Signals(ctx, ids, p.now())
	if err != nil {
		return nil, statusOf(err)
	}

	resp := &contract.GetViewerSignalsResponse{
		Signals: make(map[string]*contract.ViewerSignals, len(all)),
	}
	for id, sig := range all {
		resp.Signals[id.String()] = SignalsToContract(sig)
	}

	return resp, nil
}

// SignalsToContract converts a viewer model.
func SignalsToContract(sig *models.Signals) *contract.ViewerSignals {
	conv := func(list []models.Affinity) []*contract.Affinity {
		out := make([]*contract.Affinity, len(list))
		for i, a := range list {
			out[i] = &contract.Affinity{
				Id:         a.ID.String(),
				Weight:     float32(a.Weight),
				LastSeenAt: timestamppb.New(a.LastSeenAt),
			}
		}

		return out
	}
	out := &contract.ViewerSignals{
		Cold:       sig.Cold(),
		Categories: conv(sig.Categories),
		Channels:   conv(sig.Channels),
		Region:     sig.Region,
	}
	if sig.UpdatedAt != nil {
		out.UpdatedAt = timestamppb.New(*sig.UpdatedAt)
	}

	return out
}

// target reads the oneof of a suppression request.
func target(video, channel string) (models.SuppressionKind, uuid.UUID, error) {
	switch {
	case video != "" && channel == "":
		id, err := parseRequired("video_id", video)
		return models.SuppressVideo, id, err
	case channel != "" && video == "":
		id, err := parseRequired("channel_id", channel)
		return models.SuppressChannel, id, err
	default:
		return "", uuid.UUID{}, status.Error(codes.InvalidArgument,
			"exactly one of video_id and channel_id is required")
	}
}

// SetSuppression implements contract.Port. It is a synchronous write so the
// very next Recommend reflects it.
func (p Port) SetSuppression(
	ctx context.Context, req *contract.SetSuppressionRequest,
) (*contract.SetSuppressionResponse, error) {
	viewer, err := parseRequired("viewer_id", req.GetViewerId())
	if err != nil {
		return nil, err
	}
	kind, id, err := target(req.GetVideoId(), req.GetChannelId())
	if err != nil {
		return nil, err
	}
	created, err := p.store.SetSuppression(ctx, viewer, kind, id, p.now())
	if err != nil {
		return nil, statusOf(err)
	}

	return &contract.SetSuppressionResponse{CreatedAt: timestamppb.New(created)}, nil
}

// ClearSuppression implements contract.Port. Clearing one that does not
// exist succeeds.
func (p Port) ClearSuppression(
	ctx context.Context, req *contract.ClearSuppressionRequest,
) (*contract.ClearSuppressionResponse, error) {
	viewer, err := parseRequired("viewer_id", req.GetViewerId())
	if err != nil {
		return nil, err
	}
	kind, id, err := target(req.GetVideoId(), req.GetChannelId())
	if err != nil {
		return nil, err
	}
	if err := p.store.ClearSuppression(ctx, viewer, kind, id); err != nil {
		return nil, statusOf(err)
	}

	return &contract.ClearSuppressionResponse{}, nil
}
