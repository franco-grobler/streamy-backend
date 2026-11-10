package services

import (
	"context"
	"uuid"

	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
)

// restrictedMode asks users whether viewer's restricted mode is on. With no
// answer, because the call failed or users holds no profile for the viewer,
// it is on: guessing wrong the other way shows a viewer what they asked not
// to see (docs/design/users.md). A failed call counts as a degraded response.
func (s *Service) restrictedMode(ctx context.Context, viewer uuid.UUID) bool {
	res, err := s.ports.Users.GetViewerPreferences(ctx,
		&userscontract.GetViewerPreferencesRequest{ViewerIds: []string{viewer.String()}})
	if err != nil {
		s.degrade(ctx, "users", "GetViewerPreferences", err)
		return true
	}

	prefs, ok := res.GetPreferences()[viewer.String()]

	return !ok || prefs.GetRestrictedMode()
}

// channelOf is viewer's own channel, whose age-restricted videos they still
// find in restricted mode, or nil when they have none or users cannot say:
// every age-restricted video is then left out.
func (s *Service) channelOf(ctx context.Context, viewer uuid.UUID) *uuid.UUID {
	res, err := s.ports.Users.GetChannelForUser(ctx,
		&userscontract.GetChannelForUserRequest{UserId: viewer.String()})
	if err != nil {
		s.degrade(ctx, "users", "GetChannelForUser", err)
		return nil
	}

	id, ok := parseID(res.GetChannel().GetId())
	if !ok {
		return nil
	}

	return &id
}
