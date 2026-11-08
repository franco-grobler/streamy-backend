package api

import (
	"context"
	"encoding/base64"
	"errors"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/optional"
	"github.com/franco-grobler/go-api-gen/runtime/validate"

	"github.com/franco-grobler/streamy-backend/internal/notifications"
	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/schemas"
)

// defaultLimit is the inbox page size when a request names none, as the
// specification's default says.
const defaultLimit = 30

var _ Handler = (*Service)(nil)

// Service implements the generated Handler over the module's service.
// Requests reach it decoded and validated against cmd/notifications/api.yaml.
// Every endpoint is the caller's own: there is no notification, device or
// level a user can address but not own, so a foreign identifier is simply
// not found.
type Service struct {
	inbox models.InboxService
}

// NewService returns the handler.
func NewService(inbox models.InboxService) *Service {
	return &Service{inbox: inbox}
}

// problem turns a domain error into the response the specification
// documents. Anything unrecognised is returned as it is, and becomes a 500
// with its detail withheld.
func problem(err error, resource string, id any) error {
	var invalid *models.InvalidError

	switch {
	case errors.Is(err, models.ErrNotFound):
		return apierr.NotFound(resource, id)
	case errors.As(err, &invalid):
		return apierr.Validation().
			Field(validate.Body, invalid.Field).
			Fail("value_error", invalid.Reason)
	}

	return err
}

// encodeCursor makes the opaque cursor for the page after id.
func encodeCursor(id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(id.String()))
}

func decodeCursor(cursor string) (*uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err == nil {
		if id, err := uuid.Parse(string(raw)); err == nil {
			return &id, nil
		}
	}

	return nil, apierr.Validation().Field(validate.Query, "cursor").
		Fail("value_error", "the cursor is not one this API issued")
}

func toNotification(n models.Notification, d models.Display) MarkReadResponse {
	out := MarkReadResponse{
		Model:     schemas.Model{ID: n.ID},
		Kind:      MarkReadResponseKind(n.Kind),
		Read:      n.Read(),
		CreatedAt: n.CreatedAt,
		VideoID:   optional.FromPtr(n.VideoID),
		ChannelID: optional.FromPtr(n.ChannelID),
		CommentID: optional.FromPtr(n.CommentID),
	}
	if n.Body != "" {
		out.Body = optional.Some(n.Body)
	}
	if d.Title != "" {
		out.Title = optional.Some(d.Title)
	}
	if d.ThumbnailURL != "" {
		out.ThumbnailURL = optional.Some(d.ThumbnailURL)
	}

	return out
}

// ListNotifications implements Handler: one page of the inbox, newest
// first, labelled from video and users, or without labels when they
// cannot be reached.
func (s *Service) ListNotifications(
	ctx context.Context,
	req ListNotificationsRequest,
) (*ListNotificationsResponse, error) {
	start := time.Now()
	defer func() {
		notifications.InboxReadDuration.Record(ctx, time.Since(start).Seconds())
	}()

	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	q := req.Query
	filter := models.InboxFilter{
		UnreadOnly: q.UnreadOnly.Or(false),
		Limit:      int(q.Limit.Or(defaultLimit)),
	}
	if cursor, ok := q.Cursor.Get(); ok {
		if filter.Before, err = decodeCursor(cursor); err != nil {
			return nil, err
		}
	}

	items, more, err := s.inbox.ListInbox(ctx, caller.UserID, filter)
	if err != nil {
		return nil, err
	}
	display := s.inbox.Hydrate(ctx, items)

	res := &ListNotificationsResponse{Items: make([]MarkReadResponse, 0, len(items))}
	for _, n := range items {
		res.Items = append(res.Items, toNotification(n, display[n.ID]))
	}
	if more {
		res.NextCursor = optional.Some(encodeCursor(items[len(items)-1].ID))
	}

	return res, nil
}

// GetUnreadCount implements Handler, from the counter.
func (s *Service) GetUnreadCount(
	ctx context.Context,
	_ GetUnreadCountRequest,
) (*GetUnreadCountResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	n, err := s.inbox.UnreadCount(ctx, caller.UserID)
	if err != nil {
		return nil, err
	}

	return &GetUnreadCountResponse{Count: n}, nil
}

// MarkAllRead implements Handler.
func (s *Service) MarkAllRead(
	ctx context.Context,
	_ MarkAllReadRequest,
) (*GetUnreadCountResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	n, err := s.inbox.MarkAllRead(ctx, caller.UserID)
	if err != nil {
		return nil, err
	}

	return &GetUnreadCountResponse{Count: n}, nil
}

// DismissNotification implements Handler.
func (s *Service) DismissNotification(
	ctx context.Context,
	req DismissNotificationRequest,
) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	if err := s.inbox.Dismiss(ctx, caller.UserID, req.Path.ID); err != nil {
		return struct{}{}, problem(err, "notification", req.Path.ID)
	}

	return struct{}{}, nil
}

// MarkRead implements Handler.
func (s *Service) MarkRead(ctx context.Context, req MarkReadRequest) (*MarkReadResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	n, err := s.inbox.MarkRead(ctx, caller.UserID, req.Path.ID)
	if err != nil {
		return nil, problem(err, "notification", req.Path.ID)
	}

	display := s.inbox.Hydrate(ctx, []models.Notification{*n})
	res := toNotification(*n, display[n.ID])

	return &res, nil
}

func toPreferences(p models.Preferences) *GetNotificationPreferencesResponse {
	kinds := make(map[string]bool, len(p.Kinds))
	for k, v := range p.Kinds {
		kinds[string(k)] = v
	}

	out := &GetNotificationPreferencesResponse{
		DefaultLevel: GetNotificationPreferencesResponseDefaultLevel(p.DefaultLevel),
		Kinds:        optional.Some(kinds),
		Push:         optional.Some(p.Push),
		Email:        optional.Some(p.Email),
	}
	if p.QuietHoursStart != "" {
		out.QuietHoursStart = optional.Some(p.QuietHoursStart)
		out.QuietHoursEnd = optional.Some(p.QuietHoursEnd)
	}
	if p.TimeZone != "" {
		out.TimeZone = optional.Some(p.TimeZone)
	}

	return out
}

// GetNotificationPreferences implements Handler.
func (s *Service) GetNotificationPreferences(
	ctx context.Context,
	_ GetNotificationPreferencesRequest,
) (*GetNotificationPreferencesResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	p, err := s.inbox.GetPreferences(ctx, caller.UserID)
	if err != nil {
		return nil, err
	}

	return toPreferences(p), nil
}

// ReplaceNotificationPreferences implements Handler. The body replaces the
// preferences whole: an omitted field takes its default, not its previous
// value.
func (s *Service) ReplaceNotificationPreferences(
	ctx context.Context,
	req ReplaceNotificationPreferencesRequest,
) (*GetNotificationPreferencesResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	b := req.Body
	defaults := models.DefaultPreferences()
	p := models.Preferences{
		DefaultLevel:    models.Level(b.DefaultLevel),
		Kinds:           map[models.Kind]bool{},
		Push:            b.Push.Or(defaults.Push),
		Email:           b.Email.Or(defaults.Email),
		QuietHoursStart: b.QuietHoursStart.Or(""),
		QuietHoursEnd:   b.QuietHoursEnd.Or(""),
		TimeZone:        b.TimeZone.Or(""),
	}
	for k, v := range b.Kinds.Or(nil) {
		p.Kinds[models.Kind(k)] = v
	}

	stored, err := s.inbox.ReplacePreferences(ctx, caller.UserID, p)
	if err != nil {
		return nil, problem(err, "preferences", caller.UserID)
	}

	return toPreferences(stored), nil
}

// RegisterDevice implements Handler.
func (s *Service) RegisterDevice(
	ctx context.Context,
	req RegisterDeviceRequest,
) (*RegisterDeviceResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	d, err := s.inbox.RegisterDevice(ctx, caller.UserID, models.NewDevice{
		Platform: models.Platform(req.Body.Platform),
		Token:    req.Body.Token,
		Name:     req.Body.Name.Or(""),
	})
	if err != nil {
		return nil, err
	}

	out := &RegisterDeviceResponse{
		Model:          schemas.Model{ID: d.ID},
		Platform:       RegisterDeviceResponsePlatform(d.Platform),
		RegisteredAt:   d.RegisteredAt,
		LastDeliveryAt: optional.FromPtr(d.LastDeliveryAt),
	}
	if d.Name != "" {
		out.Name = optional.Some(d.Name)
	}

	return out, nil
}

// DeregisterDevice implements Handler.
func (s *Service) DeregisterDevice(
	ctx context.Context,
	req DeregisterDeviceRequest,
) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	if err := s.inbox.DeregisterDevice(ctx, caller.UserID, req.Path.ID); err != nil {
		return struct{}{}, problem(err, "device", req.Path.ID)
	}

	return struct{}{}, nil
}

// GetNotificationLevel implements Handler. A channel with no level of its
// own follows the caller's default, and is not found.
func (s *Service) GetNotificationLevel(
	ctx context.Context,
	req GetNotificationLevelRequest,
) (*GetNotificationLevelResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	level, ok, err := s.inbox.GetLevel(ctx, caller.UserID, req.Path.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apierr.NotFound("", nil).WithDetail(
			"channel %s has no level of its own: it follows the default level", req.Path.ID)
	}

	return &GetNotificationLevelResponse{
		ChannelID: req.Path.ID,
		Level:     GetNotificationPreferencesResponseDefaultLevel(level),
	}, nil
}

// SetNotificationLevel implements Handler.
func (s *Service) SetNotificationLevel(
	ctx context.Context,
	req SetNotificationLevelRequest,
) (*GetNotificationLevelResponse, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}

	sub, err := s.inbox.SetLevel(ctx, caller.UserID, req.Path.ID, models.Level(req.Body.Level))
	if err != nil {
		return nil, problem(err, "channel", req.Path.ID)
	}

	return &GetNotificationLevelResponse{
		ChannelID: sub.ChannelID,
		Level:     GetNotificationPreferencesResponseDefaultLevel(sub.Level),
	}, nil
}

// ResetNotificationLevel implements Handler.
func (s *Service) ResetNotificationLevel(
	ctx context.Context,
	req ResetNotificationLevelRequest,
) (struct{}, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return struct{}{}, err
	}

	if err := s.inbox.ResetLevel(ctx, caller.UserID, req.Path.ID); err != nil {
		return struct{}{}, problem(err, "channel", req.Path.ID)
	}

	return struct{}{}, nil
}
