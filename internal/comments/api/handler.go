package api

import (
	"context"
	"errors"
	"net/http"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/comments"
	"github.com/franco-grobler/streamy-backend/internal/comments/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/schemas"
)

var _ Handler = (*Service)(nil)

// Service implements the generated Handler: the business logic behind each
// operation in cmd/comments/api.yaml. Requests reach it decoded and
// validated.
type Service struct {
	comments   models.Comments
	moderation models.Moderation
	users      userscontract.Port
	video      videocontract.Port
}

// NewService returns the handler.
func NewService(
	c models.Comments,
	m models.Moderation,
	users userscontract.Port,
	video videocontract.Port,
) *Service {
	return &Service{comments: c, moderation: m, users: users, video: video}
}

// ListComments implements Handler: one indexed query for the page and one
// batched GetChannels for its authors, whatever the page size.
func (s *Service) ListComments(
	ctx context.Context,
	req ListCommentsRequest,
) (*ListCommentsResponse, error) {
	defer observeThread(ctx, "comments", time.Now())

	viewer := viewerOf(ctx)
	if err := s.requireVisible(ctx, viewer, req.Path.ID); err != nil {
		return nil, err
	}

	page, err := s.comments.ListThread(ctx, models.ThreadQuery{
		VideoID: req.Path.ID,
		Sort:    models.Sort(req.Query.Sort.Or(ListCommentsQueryParamsSortRelevance)),
		Cursor:  req.Query.Cursor.Or(""),
		Limit:   int(req.Query.Limit.Or(20)),
		Viewer:  viewer,
	})
	if err != nil {
		return nil, problem(err)
	}

	return s.page(ctx, page), nil
}

// CreateComment implements Handler.
func (s *Service) CreateComment(
	ctx context.Context,
	req CreateCommentRequest,
) (*CreateCommentResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	if err := s.requireVisible(ctx, &caller.UserID, req.Path.ID); err != nil {
		return nil, err
	}

	found, err := s.video.GetVideos(ctx, &videocontract.GetVideosRequest{
		VideoIds: []string{req.Path.ID.String()},
	})
	if err != nil {
		comments.Logger.WarnContext(ctx, "video: GetVideos failed", "error", err)
		return nil, unavailable("the video could not be looked up; try again")
	}
	video := found.GetVideos()[req.Path.ID.String()]
	if video == nil {
		return nil, apierr.NotFound("video", req.Path.ID)
	}
	videoChannel, err := uuid.Parse(video.GetChannelId())
	if err != nil {
		return nil, err
	}

	author, err := s.authorChannel(ctx, caller.UserID)
	if err != nil {
		return nil, err
	}

	c, err := s.comments.Create(ctx, models.NewComment{
		VideoID:         req.Path.ID,
		VideoChannelID:  videoChannel,
		AuthorChannelID: author.id,
		AuthorUserID:    caller.UserID,
		Text:            req.Body.Text,
	})
	if err != nil {
		return nil, problem(err)
	}

	return comment(c, author.channels()), nil
}

// GetComment implements Handler. A comment that is not published is shown
// only to its author and to the video's creator.
func (s *Service) GetComment(
	ctx context.Context,
	req GetCommentRequest,
) (*CreateCommentResponse, error) {
	viewer := viewerOf(ctx)

	c, err := s.comments.Get(ctx, req.Path.ID, viewer)
	if err != nil {
		return nil, problem(err)
	}

	if c.State != models.StatePublished {
		if c.State == models.StateDeleted || viewer == nil {
			return nil, apierr.NotFound("comment", req.Path.ID)
		}
		if *viewer != c.AuthorUserID {
			creator, err := s.isCreator(ctx, *viewer, c.VideoChannelID)
			if err != nil {
				return nil, err
			}
			if !creator {
				return nil, apierr.NotFound("comment", req.Path.ID)
			}
		}
	}

	if err := s.requireVisible(ctx, viewer, c.VideoID); err != nil {
		return nil, err
	}

	return comment(c, s.hydrate(ctx, []models.Comment{*c})), nil
}

// UpdateComment implements Handler. Only the author may edit.
func (s *Service) UpdateComment(
	ctx context.Context,
	req UpdateCommentRequest,
) (*CreateCommentResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	c, err := s.comments.Get(ctx, req.Path.ID, nil)
	if err != nil {
		return nil, problem(err)
	}
	if c.AuthorUserID != caller.UserID {
		return nil, apierr.Forbidden("only the author may edit a comment")
	}

	c, err = s.comments.Edit(ctx, req.Path.ID, req.Body.Text)
	if err != nil {
		return nil, problem(err)
	}

	return comment(c, s.hydrate(ctx, []models.Comment{*c})), nil
}

// DeleteComment implements Handler: the author, or the video's creator.
func (s *Service) DeleteComment(ctx context.Context, req DeleteCommentRequest) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	c, err := s.comments.Get(ctx, req.Path.ID, nil)
	if err != nil {
		return struct{}{}, problem(err)
	}

	if c.AuthorUserID != caller.UserID {
		creator, err := s.isCreator(ctx, caller.UserID, c.VideoChannelID)
		if err != nil {
			return struct{}{}, err
		}
		if !creator {
			return struct{}{}, apierr.Forbidden(
				"only the author or the video's creator may remove a comment",
			)
		}
	}

	return struct{}{}, problem(s.comments.Delete(ctx, req.Path.ID))
}

// ListReplies implements Handler.
func (s *Service) ListReplies(
	ctx context.Context,
	req ListRepliesRequest,
) (*ListCommentsResponse, error) {
	defer observeThread(ctx, "replies", time.Now())

	viewer := viewerOf(ctx)
	parent, err := s.comments.Get(ctx, req.Path.ID, nil)
	if err != nil {
		return nil, problem(err)
	}
	if parent.ParentID != nil ||
		(parent.State != models.StatePublished && parent.State != models.StateDeleted) {
		return nil, apierr.NotFound("comment", req.Path.ID)
	}

	if err := s.requireVisible(ctx, viewer, parent.VideoID); err != nil {
		return nil, err
	}

	page, err := s.comments.ListReplies(
		ctx, req.Path.ID, req.Query.Cursor.Or(""), int(req.Query.Limit.Or(20)), viewer,
	)
	if err != nil {
		return nil, problem(err)
	}

	return s.page(ctx, page), nil
}

// CreateReply implements Handler. A reply to a reply attaches to the same
// top-level parent and records whom it answers.
func (s *Service) CreateReply(
	ctx context.Context,
	req CreateReplyRequest,
) (*CreateCommentResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	target, err := s.comments.Get(ctx, req.Path.ID, nil)
	if err != nil {
		return nil, problem(err)
	}
	if target.State != models.StatePublished {
		return nil, apierr.NotFound("comment", req.Path.ID)
	}

	parent, replyTo := target.ID, req.Body.ReplyToChannelID.Ptr()
	if target.ParentID != nil {
		parent = *target.ParentID
		if replyTo == nil {
			replyTo = &target.AuthorChannelID
		}
	}

	if err := s.requireVisible(ctx, &caller.UserID, target.VideoID); err != nil {
		return nil, err
	}

	author, err := s.authorChannel(ctx, caller.UserID)
	if err != nil {
		return nil, err
	}

	c, err := s.comments.Create(ctx, models.NewComment{
		VideoID:          target.VideoID,
		VideoChannelID:   target.VideoChannelID,
		AuthorChannelID:  author.id,
		AuthorUserID:     caller.UserID,
		ParentID:         &parent,
		ReplyToChannelID: replyTo,
		Text:             req.Body.Text,
	})
	if err != nil {
		return nil, problem(err)
	}

	return comment(c, author.channels()), nil
}

// SetCommentRating implements Handler.
func (s *Service) SetCommentRating(
	ctx context.Context,
	req SetCommentRatingRequest,
) (*CreateCommentResponse, error) {
	return s.rate(ctx, req.Path.ID, models.Rating(req.Body.Rating))
}

// DeleteCommentRating implements Handler.
func (s *Service) DeleteCommentRating(
	ctx context.Context,
	req DeleteCommentRatingRequest,
) (*CreateCommentResponse, error) {
	return s.rate(ctx, req.Path.ID, models.RatingNone)
}

func (s *Service) rate(
	ctx context.Context,
	id uuid.UUID,
	r models.Rating,
) (*CreateCommentResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	if _, err := s.visibleComment(ctx, caller.UserID, id); err != nil {
		return nil, err
	}

	c, err := s.comments.SetRating(ctx, id, caller.UserID, r)
	if err != nil {
		return nil, problem(err)
	}

	return comment(c, s.hydrate(ctx, []models.Comment{*c})), nil
}

// ReportComment implements Handler.
func (s *Service) ReportComment(ctx context.Context, req ReportCommentRequest) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	if _, err := s.visibleComment(ctx, caller.UserID, req.Path.ID); err != nil {
		return struct{}{}, err
	}

	return struct{}{}, problem(s.moderation.Report(ctx, models.Report{
		CommentID:  req.Path.ID,
		ReporterID: caller.UserID,
		Reason:     string(req.Body.Reason),
		Detail:     req.Body.Detail.Ptr(),
	}))
}

// PinComment implements Handler.
func (s *Service) PinComment(
	ctx context.Context,
	req PinCommentRequest,
) (*CreateCommentResponse, error) {
	return s.creatorControl(ctx, req.Path.ID, func(id uuid.UUID) (*models.Comment, error) {
		return s.comments.SetPinned(ctx, id, true)
	})
}

// UnpinComment implements Handler.
func (s *Service) UnpinComment(
	ctx context.Context,
	req UnpinCommentRequest,
) (*CreateCommentResponse, error) {
	return s.creatorControl(ctx, req.Path.ID, func(id uuid.UUID) (*models.Comment, error) {
		return s.comments.SetPinned(ctx, id, false)
	})
}

// HeartComment implements Handler.
func (s *Service) HeartComment(
	ctx context.Context,
	req HeartCommentRequest,
) (*CreateCommentResponse, error) {
	return s.creatorControl(ctx, req.Path.ID, func(id uuid.UUID) (*models.Comment, error) {
		return s.comments.SetHearted(ctx, id, true)
	})
}

// UnheartComment implements Handler.
func (s *Service) UnheartComment(
	ctx context.Context,
	req UnheartCommentRequest,
) (*CreateCommentResponse, error) {
	return s.creatorControl(ctx, req.Path.ID, func(id uuid.UUID) (*models.Comment, error) {
		return s.comments.SetHearted(ctx, id, false)
	})
}

// ApproveComment implements Handler.
func (s *Service) ApproveComment(
	ctx context.Context,
	req ApproveCommentRequest,
) (*CreateCommentResponse, error) {
	return s.creatorDecision(ctx, req.Path.ID, func(id uuid.UUID) (*models.Comment, error) {
		return s.moderation.Approve(ctx, id)
	})
}

// RejectComment implements Handler. The body is optional: without one, the
// author is not blocked.
func (s *Service) RejectComment(
	ctx context.Context,
	req RejectCommentRequest,
) (*CreateCommentResponse, error) {
	block := false
	if body, ok := req.Body.Get(); ok {
		block = body.BlockAuthor.Or(false)
	}

	return s.creatorDecision(ctx, req.Path.ID, func(id uuid.UUID) (*models.Comment, error) {
		return s.moderation.Reject(ctx, id, block)
	})
}

// GetCommentSettings implements Handler.
func (s *Service) GetCommentSettings(
	ctx context.Context,
	req GetCommentSettingsRequest,
) (*GetCommentSettingsResponse, error) {
	if err := s.requireOwnChannel(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	set, err := s.moderation.GetSettings(ctx, req.Path.ID)
	if err != nil {
		return nil, err
	}

	return settings(set), nil
}

// ReplaceCommentSettings implements Handler.
func (s *Service) ReplaceCommentSettings(
	ctx context.Context,
	req ReplaceCommentSettingsRequest,
) (*GetCommentSettingsResponse, error) {
	if err := s.requireOwnChannel(ctx, req.Path.ID); err != nil {
		return nil, err
	}

	set, err := s.moderation.ReplaceSettings(ctx, models.Settings{
		ChannelID:         req.Path.ID,
		Policy:            models.Policy(req.Body.Policy),
		HoldSuspected:     req.Body.HoldSuspected.Or(false),
		BlockedWords:      req.Body.BlockedWords.Or(nil),
		BlockedChannelIDs: req.Body.BlockedChannelIds.Or(nil),
	})
	if err != nil {
		return nil, err
	}

	return settings(set), nil
}

// ListModerationQueue implements Handler.
func (s *Service) ListModerationQueue(
	ctx context.Context,
	req ListModerationQueueRequest,
) (*ListModerationQueueResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	creator, err := s.isCreator(ctx, caller.UserID, req.Path.ID)
	if err != nil {
		return nil, err
	}
	if !creator {
		return nil, apierr.Forbidden("only the channel's owner may moderate its comments")
	}

	var reason *models.Reason
	if r, ok := req.Query.Reason.Get(); ok {
		reason = new(models.Reason(r))
	}

	page, err := s.moderation.Queue(
		ctx, req.Path.ID, reason, req.Query.Cursor.Or(""), int(req.Query.Limit.Or(20)),
	)
	if err != nil {
		return nil, problem(err)
	}

	queued := make([]models.Comment, len(page.Items))
	for i, item := range page.Items {
		queued[i] = item.Comment
	}
	authors := s.hydrate(ctx, queued)

	out := &ListModerationQueueResponse{
		Items:      make([]ListModerationQueueResponseItemsItem, 0, len(page.Items)),
		NextCursor: next(page.Next),
	}
	for _, item := range page.Items {
		reasons := make([]ReportCommentBodyReason, len(item.ReportReasons))
		for i, r := range item.ReportReasons {
			reasons[i] = ReportCommentBodyReason(r)
		}
		out.Items = append(out.Items, ListModerationQueueResponseItemsItem{
			Model:         schemas.Model{ID: item.ID},
			Comment:       *comment(&item.Comment, authors),
			Reason:        ListModerationQueueResponseItemsItemReason(item.Reason),
			ReportCount:   optional.Some(item.ReportCount),
			ReportReasons: optional.Some(reasons),
			QueuedAt:      item.QueuedAt,
		})
	}

	return out, nil
}

// visibleComment returns a published comment on a video the caller can
// watch, or the 404 for one they cannot reach.
func (s *Service) visibleComment(
	ctx context.Context,
	caller, id uuid.UUID,
) (*models.Comment, error) {
	c, err := s.comments.Get(ctx, id, nil)
	if err != nil {
		return nil, problem(err)
	}
	if c.State != models.StatePublished {
		return nil, apierr.NotFound("comment", id)
	}

	if err := s.requireVisible(ctx, &caller, c.VideoID); err != nil {
		return nil, err
	}

	return c, nil
}

// creatorControl runs a control only the video's creator may use on a
// published comment.
func (s *Service) creatorControl(
	ctx context.Context,
	id uuid.UUID,
	apply func(uuid.UUID) (*models.Comment, error),
) (*CreateCommentResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	c, err := s.comments.Get(ctx, id, nil)
	if err != nil {
		return nil, problem(err)
	}
	if c.State != models.StatePublished {
		return nil, apierr.NotFound("comment", id)
	}

	return s.asCreator(ctx, caller.UserID, c, apply)
}

// creatorDecision runs a moderation decision, which only the creator whose
// queue holds the comment may make.
func (s *Service) creatorDecision(
	ctx context.Context,
	id uuid.UUID,
	apply func(uuid.UUID) (*models.Comment, error),
) (*CreateCommentResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	c, err := s.comments.Get(ctx, id, nil)
	if err != nil {
		return nil, problem(err)
	}

	return s.asCreator(ctx, caller.UserID, c, apply)
}

func (s *Service) asCreator(
	ctx context.Context,
	caller uuid.UUID,
	c *models.Comment,
	apply func(uuid.UUID) (*models.Comment, error),
) (*CreateCommentResponse, error) {
	creator, err := s.isCreator(ctx, caller, c.VideoChannelID)
	if err != nil {
		return nil, err
	}
	if !creator {
		return nil, apierr.Forbidden("only the video's creator may do this")
	}

	updated, err := apply(c.ID)
	if err != nil {
		return nil, problem(err)
	}

	return comment(updated, s.hydrate(ctx, []models.Comment{*updated})), nil
}

// author is the caller's channel, which a comment is published as.
type author struct {
	id      uuid.UUID
	channel *userscontract.Channel
}

func (a author) channels() map[uuid.UUID]*userscontract.Channel {
	return map[uuid.UUID]*userscontract.Channel{a.id: a.channel}
}

// authorChannel finds the caller's channel. A comment is published as a
// channel, so a user without one cannot comment yet.
func (s *Service) authorChannel(ctx context.Context, user uuid.UUID) (author, error) {
	res, err := s.users.GetChannelForUser(ctx, &userscontract.GetChannelForUserRequest{
		UserId: user.String(),
	})
	if err != nil {
		comments.Logger.WarnContext(ctx, "users: GetChannelForUser failed", "error", err)
		return author{}, unavailable("your channel could not be looked up; try again")
	}
	if res.GetChannel() == nil {
		return author{}, apierr.Forbidden("create a channel to comment as")
	}

	id, err := uuid.Parse(res.GetChannel().GetId())
	if err != nil {
		return author{}, err
	}

	return author{id: id, channel: res.GetChannel()}, nil
}

// isCreator reports whether user owns channel. Ownership is the users
// module's to say; if it cannot, the request fails rather than guessing.
func (s *Service) isCreator(ctx context.Context, user, channel uuid.UUID) (bool, error) {
	res, err := s.users.GetChannelForUser(ctx, &userscontract.GetChannelForUserRequest{
		UserId: user.String(),
	})
	if err != nil {
		comments.Logger.WarnContext(ctx, "users: GetChannelForUser failed", "error", err)
		return false, unavailable(
			"whether you own this channel could not be established; try again",
		)
	}

	return res.GetChannel().GetId() == channel.String(), nil
}

// requireOwnChannel returns the 404 for an unknown channel and the 403 for
// someone else's.
func (s *Service) requireOwnChannel(ctx context.Context, channel uuid.UUID) error {
	caller, err := authn.Require(ctx)
	if err != nil {
		return err
	}

	res, err := s.users.GetChannels(ctx, &userscontract.GetChannelsRequest{
		ChannelIds: []string{channel.String()},
	})
	if err != nil {
		comments.Logger.WarnContext(ctx, "users: GetChannels failed", "error", err)
		return unavailable("the channel could not be looked up; try again")
	}

	found := res.GetChannels()[channel.String()]
	switch {
	case found == nil:
		return apierr.NotFound("channel", channel)
	case found.GetUserId() != caller.UserID.String():
		return apierr.Forbidden("only the channel's owner may manage its comments")
	}

	return nil
}

// requireVisible returns the 404 for a video the viewer cannot watch, and a
// 503 when video cannot say: guessing wrong would expose a private video's
// comments.
func (s *Service) requireVisible(ctx context.Context, viewer *uuid.UUID, video uuid.UUID) error {
	req := &videocontract.IsVisibleToRequest{VideoIds: []string{video.String()}}
	if viewer != nil {
		req.ViewerId = viewer.String()
	}

	res, err := s.video.IsVisibleTo(ctx, req)
	if err != nil {
		comments.Logger.WarnContext(ctx, "video: IsVisibleTo failed", "error", err)
		return unavailable("whether the video can be watched could not be established; try again")
	}
	if !res.GetVisible()[video.String()] {
		return apierr.NotFound("video", video)
	}

	return nil
}

// hydrate fetches the authors of a page of comments in one GetChannels call.
// If users fails, the page renders without authors rather than failing: a
// thread without names is better than no thread.
func (s *Service) hydrate(
	ctx context.Context,
	page []models.Comment,
) map[uuid.UUID]*userscontract.Channel {
	seen := make(map[uuid.UUID]bool, len(page))
	ids := make([]string, 0, len(page))
	for _, c := range page {
		if c.State == models.StateDeleted || seen[c.AuthorChannelID] {
			continue
		}
		seen[c.AuthorChannelID] = true
		ids = append(ids, c.AuthorChannelID.String())
	}

	if len(ids) == 0 {
		comments.HydrationCalls.Record(ctx, 0)
		return nil
	}
	comments.HydrationCalls.Record(ctx, 1)

	res, err := s.users.GetChannels(ctx, &userscontract.GetChannelsRequest{ChannelIds: ids})
	if err != nil {
		comments.Logger.WarnContext(ctx, "users: GetChannels failed; rendering without authors",
			"error", err)
		return nil
	}

	out := make(map[uuid.UUID]*userscontract.Channel, len(res.GetChannels()))
	for raw, c := range res.GetChannels() {
		if id, err := uuid.Parse(raw); err == nil {
			out[id] = c
		}
	}

	return out
}

func (s *Service) page(
	ctx context.Context,
	page models.Page[models.Comment],
) *ListCommentsResponse {
	authors := s.hydrate(ctx, page.Items)

	out := &ListCommentsResponse{
		Items:      make([]CreateCommentResponse, 0, len(page.Items)),
		NextCursor: next(page.Next),
	}
	for i := range page.Items {
		out.Items = append(out.Items, *comment(&page.Items[i], authors))
	}

	return out
}

func observeThread(ctx context.Context, kind string, start time.Time) {
	comments.ThreadDuration.Record(ctx, time.Since(start).Seconds(),
		metric.WithAttributes(attribute.String("kind", kind)))
}

func viewerOf(ctx context.Context) *uuid.UUID {
	if caller, ok := authn.FromContext(ctx); ok {
		return &caller.UserID
	}

	return nil
}

func comment(
	c *models.Comment,
	authors map[uuid.UUID]*userscontract.Channel,
) *CreateCommentResponse {
	out := &CreateCommentResponse{
		TimeStampedModel: schemas.TimeStampedModel{
			Model:     schemas.Model{ID: c.ID},
			CreatedAt: c.CreatedAt,
			UpdatedAt: c.UpdatedAt,
		},
		VideoID:          c.VideoID,
		AuthorChannelID:  c.AuthorChannelID,
		ParentID:         optional.FromPtr(c.ParentID),
		ReplyToChannelID: optional.FromPtr(c.ReplyToChannelID),
		Text:             c.Text,
		State:            CreateCommentResponseState(c.State),
		Edited:           optional.Some(c.Edited),
		Pinned:           optional.Some(c.Pinned),
		Hearted:          optional.Some(c.Hearted),
		Likes:            c.Likes,
		Dislikes:         c.Dislikes,
	}
	if c.ParentID == nil {
		out.ReplyCount = optional.Some(c.ReplyCount)
	}
	if c.ViewerRating != models.RatingNone {
		out.ViewerRating = optional.Some(CreateCommentResponseViewerRating(c.ViewerRating))
	}
	if a := authors[c.AuthorChannelID]; a != nil && c.State != models.StateDeleted {
		author := CreateCommentResponseAuthor{Handle: a.GetHandle(), Title: a.GetTitle()}
		if a.GetAvatarUrl() != "" {
			author.AvatarURL = optional.Some(a.GetAvatarUrl())
		}
		out.Author = optional.Some(author)
	}

	return out
}

func settings(s *models.Settings) *GetCommentSettingsResponse {
	return &GetCommentSettingsResponse{
		Policy:            GetCommentSettingsResponsePolicy(s.Policy),
		HoldSuspected:     optional.Some(s.HoldSuspected),
		BlockedWords:      optional.Some(s.BlockedWords),
		BlockedChannelIds: optional.Some(s.BlockedChannelIDs),
	}
}

func next(cursor string) optional.Optional[string] {
	if cursor == "" {
		return optional.Unset[string]()
	}

	return optional.Some(cursor)
}

// problem renders the services' expected failures.
func problem(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, models.ErrNotFound):
		return apierr.NotFound("comment", nil).WithDetail("no such comment")
	case errors.Is(err, models.ErrInvalidCursor):
		return apierr.Validation().Field("query", "cursor").
			Fail("cursor_invalid", "Input should be a cursor from a previous page")
	case errors.Is(err, models.ErrCommentsDisabled):
		return apierr.Forbidden("comments are disabled on this channel")
	case errors.Is(err, models.ErrNotTopLevel):
		return apierr.BadRequest(
			"only a top-level comment supports this; replies stay two levels deep",
		)
	case errors.Is(err, models.ErrAlreadyDecided):
		return apierr.Conflict("the comment has already been decided")
	case errors.Is(err, models.ErrErased):
		return apierr.Forbidden("this account has been deleted")
	default:
		return err
	}
}

func unavailable(detail string) *apierr.Problem {
	return apierr.New(http.StatusServiceUnavailable, "service_unavailable", "Service unavailable").
		WithDetail("%s", detail)
}
