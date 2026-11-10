package api

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"
	"github.com/franco-grobler/go-api-gen/runtime/validate"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/internal/search/services"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
)

var _ Handler = (*Service)(nil)

// Service implements the generated Handler over the module's service.
// Requests reach it decoded and validated against cmd/search/api.yaml.
type Service struct {
	search models.SearchService
	// operator reports whether a user may use the operator endpoints.
	operator func(uuid.UUID) bool
}

// NewService returns the handler. operator decides who may reindex and
// inspect documents; the module passes the configured list.
func NewService(search models.SearchService, operator func(uuid.UUID) bool) *Service {
	return &Service{search: search, operator: operator}
}

// problem turns a domain error into the response the specification
// documents. Anything unrecognised is returned as it is, and becomes a 500
// with its detail withheld.
func problem(err error, resource string, id any) error {
	switch {
	case errors.Is(err, models.ErrNotFound):
		return apierr.NotFound(resource, id)
	case errors.Is(err, models.ErrReindexRunning):
		return apierr.Conflict("%s", err.Error())
	}

	return err
}

// viewer is the signed-in caller, or nil for an anonymous one.
func viewer(ctx context.Context) *uuid.UUID {
	if c, ok := authn.FromContext(ctx); ok {
		return &c.UserID
	}

	return nil
}

// requireOperator refuses anyone the configuration does not name.
func (s *Service) requireOperator(ctx context.Context) error {
	caller, err := authn.Require(ctx)
	if err != nil {
		return err
	}
	if !s.operator(caller.UserID) {
		return apierr.Forbidden("this endpoint is for operators")
	}

	return nil
}

func badCursor() error {
	return apierr.Validation().Field(validate.Query, "cursor").
		Fail("value_error", "the cursor is not one this API issued")
}

func decodeCursor(cursor optional.Optional[string]) (*models.Cursor, error) {
	raw, ok := cursor.Get()
	if !ok {
		return nil, nil
	}

	c, err := services.DecodeCursor(raw)
	if err != nil {
		return nil, badCursor()
	}

	return c, nil
}

// resolution reads a height such as 720 from "720p".
func resolution(r SearchQueryParamsMinResolution) *int32 {
	n, err := strconv.ParseInt(strings.TrimSuffix(string(r), "p"), 10, 32)
	if err != nil {
		return nil
	}
	h := int32(n)

	return &h
}

// Search implements Handler.
func (s *Service) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	p := req.Query
	after, err := decodeCursor(p.Cursor)
	if err != nil {
		return nil, err
	}

	q := models.Query{
		Text:           p.Q,
		UploadedAfter:  p.UploadedAfter.Ptr(),
		UploadedBefore: p.UploadedBefore.Ptr(),
		MinDuration:    p.MinDurationSeconds.Ptr(),
		MaxDuration:    p.MaxDurationSeconds.Ptr(),
		HasCaptions:    p.HasCaptions.Ptr(),
		Sort:           models.Sort(p.Sort.Or(SearchQueryParamsSortRelevance)),
		After:          after,
		Limit:          int(p.Limit.Or(0)),
	}
	if t, ok := p.Type.Get(); ok {
		q.Types = []models.EntityType{models.EntityType(t)}
	}
	if r, ok := p.MinResolution.Get(); ok {
		q.MinResolution = resolution(r)
	}

	results, err := s.search.Search(ctx, q, viewer(ctx))
	if errors.Is(err, services.ErrBadCursor) {
		return nil, badCursor()
	}
	if err != nil {
		return nil, err
	}

	out := &SearchResponse{
		Items:    make([]SearchResponseItemsItem, len(results.Items)),
		Degraded: optional.Some(append([]string{}, results.Degraded...)),
	}
	for i, r := range results.Items {
		out.Items[i] = toItem(r)
	}
	if results.Next != nil {
		out.NextCursor = optional.Some(services.EncodeCursor(results.Next))
	}

	return out, nil
}

func some[T comparable](v T) optional.Optional[T] {
	var zero T
	if v == zero {
		return optional.Unset[T]()
	}

	return optional.Some(v)
}

// toItem renders a result from what its owner returned, falling back on what
// the index holds where the owner could not be asked.
func toItem(r *models.Result) SearchResponseItemsItem {
	item := SearchResponseItemsItem{
		Type:  SearchQueryParamsType(r.Type),
		Score: optional.Some(r.Score),
	}

	var channelID optional.Optional[uuid.UUID]
	if r.ChannelID != nil {
		channelID = optional.Some(*r.ChannelID)
	}

	switch r.Type {
	case models.TypeVideo:
		v := SearchResponseItemsItemVideo{
			ID:           r.ID,
			Title:        r.Title,
			Description:  some(r.Description),
			ChannelID:    channelID,
			ChannelTitle: some(r.ChannelTitle),
			PublishedAt:  optional.Some(r.PublishedAt),
		}
		if r.Video != nil {
			v.Title = r.Video.GetTitle()
			v.Description = some(r.Video.GetDescription())
			v.ThumbnailURL = some(r.Video.GetThumbnailUrl())
			v.DurationSeconds = optional.Some(r.Video.GetDurationSeconds())
			if r.Video.GetPublishedAt() != nil {
				v.PublishedAt = optional.Some(r.Video.GetPublishedAt().AsTime().UTC())
			}
		}
		if r.Stats != nil {
			v.Views = optional.Some(r.Stats.GetViews())
			v.Likes = optional.Some(r.Stats.GetLikes())
		}
		item.Video = optional.Some(v)

	case models.TypeChannel:
		c := SearchResponseItemsItemChannel{
			ID:          r.ID,
			Title:       r.Title,
			Description: some(r.Description),
		}
		if r.Channel != nil {
			c.Title = r.Channel.GetTitle()
			c.Handle = some(r.Channel.GetHandle())
			c.Description = some(r.Channel.GetDescription())
			c.AvatarURL = some(r.Channel.GetAvatarUrl())
		}
		item.Channel = optional.Some(c)

	case models.TypePlaylist:
		p := SearchResponseItemsItemPlaylist{
			ID:           r.ID,
			Title:        r.Title,
			Description:  some(r.Description),
			ChannelID:    channelID,
			ChannelTitle: some(r.ChannelTitle),
		}
		if r.Playlist != nil {
			p.Title = r.Playlist.GetTitle()
			p.Description = some(r.Playlist.GetDescription())
			p.ItemCount = optional.Some(r.Playlist.GetItemCount())
			p.ThumbnailURL = some(r.Playlist.GetThumbnailUrl())
		}
		item.Playlist = optional.Some(p)
	}

	return item
}

// Suggest implements Handler.
func (s *Service) Suggest(ctx context.Context, req SuggestRequest) (*SuggestResponse, error) {
	got, err := s.search.Suggest(ctx, req.Query.Q, int(req.Query.Limit.Or(0)), viewer(ctx))
	if err != nil {
		return nil, err
	}

	return &SuggestResponse{Items: got.Terms, Personalised: optional.Some(got.Personalised)}, nil
}

// Reindex implements Handler. The body is optional: without one, the whole
// index is rebuilt.
func (s *Service) Reindex(ctx context.Context, req ReindexRequest) (*ReindexResponse, error) {
	if err := s.requireOperator(ctx); err != nil {
		return nil, err
	}

	var (
		only *models.EntityType
		body = req.Body.Or(ReindexBody{})
	)
	if t, ok := body.Type.Get(); ok {
		typ := models.EntityType(t)
		only = &typ
	}

	job, err := s.search.Reindex(ctx, only, body.Since.Ptr())
	if err != nil {
		return nil, problem(err, "", nil)
	}

	out := &ReindexResponse{
		ID:               job.ID,
		State:            ReindexResponseState(job.State),
		DocumentsIndexed: optional.Some(job.DocumentsIndexed),
	}
	if job.Type != nil {
		out.Type = optional.Some(SearchQueryParamsType(*job.Type))
	}

	return out, nil
}

// GetIndexDocument implements Handler.
func (s *Service) GetIndexDocument(
	ctx context.Context,
	req GetIndexDocumentRequest,
) (*GetIndexDocumentResponse, error) {
	if err := s.requireOperator(ctx); err != nil {
		return nil, err
	}

	d, err := s.search.GetDocument(ctx, req.Path.ID)
	if err != nil {
		return nil, problem(err, "indexed document", req.Path.ID)
	}

	signals := map[string]float64{
		"views": float64(d.Views),
		"likes": float64(d.Likes),
	}
	if d.DurationSeconds != nil {
		signals["durationSeconds"] = float64(*d.DurationSeconds)
	}
	if d.MaxResolution != nil {
		signals["maxResolution"] = float64(*d.MaxResolution)
	}
	if d.HasCaptions != nil {
		signals["hasCaptions"] = 0
		if *d.HasCaptions {
			signals["hasCaptions"] = 1
		}
	}
	if d.Type == models.TypeVideo {
		signals["ageRestricted"] = 0
		if d.AgeRestricted {
			signals["ageRestricted"] = 1
		}
	}

	out := &GetIndexDocumentResponse{
		ID:        d.EntityID,
		Type:      SearchQueryParamsType(d.Type),
		Text:      optional.Some(d.Text),
		Signals:   optional.Some(signals),
		IndexedAt: optional.Some(d.IndexedAt),
	}
	if d.State != nil {
		out.LastEventAt = optional.Some(d.State.LastEventAt)
		if d.State.LastEventID != nil {
			out.LastEventID = optional.Some(*d.State.LastEventID)
		}
	}

	return out, nil
}
