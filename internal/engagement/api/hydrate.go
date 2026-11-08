package api

import (
	"context"

	"github.com/franco-grobler/streamy-backend/internal/engagement"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
)

// channels hydrates the channels a page names with one GetChannels call,
// however many rows name them. A channel users does not know is absent from
// the map; the map itself is nil when users could not be reached, so that a
// caller can tell a channel that is gone from one that could not be looked
// up, and serve the page without its channels rather than fail it.
func (s *Service) channels(ctx context.Context, ids []string) map[string]*userscontract.Channel {
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return map[string]*userscontract.Channel{}
	}

	res, err := s.users.GetChannels(ctx, &userscontract.GetChannelsRequest{ChannelIds: unique})
	if err != nil {
		engagement.Logger.WarnContext(ctx, "users: GetChannels failed; channels unhydrated",
			"error", err)
		return nil
	}
	if found := res.GetChannels(); found != nil {
		return found
	}

	return map[string]*userscontract.Channel{}
}
