package services

import (
	"context"
	"fmt"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// dropRestricted removes, when the video is age-restricted, the recipients
// whose restricted mode is on: a new upload they would not be shown is not
// announced to them either. It returns the recipients left and how many were
// dropped.
//
// Restricted mode fails safe (docs/design/users.md), and here that means
// failing the page: when video or users cannot answer, the error releases
// the job for a later attempt at the same cursor, as an engagement failure
// does, rather than notifying a restricted viewer or dropping everyone. A
// recipient users holds no profile for is treated as restricted.
func (s *Service) dropRestricted(
	ctx context.Context,
	j *Job,
	recipients []uuid.UUID,
) ([]uuid.UUID, int, error) {
	if len(recipients) == 0 {
		return recipients, 0, nil
	}

	restricted, err := s.ageRestricted(ctx, j)
	if err != nil || !restricted {
		return recipients, 0, err
	}

	ids := make([]string, len(recipients))
	for i, r := range recipients {
		ids[i] = r.String()
	}
	res, err := s.ports.Users.GetViewerPreferences(ctx,
		&userscontract.GetViewerPreferencesRequest{ViewerIds: ids})
	if err != nil {
		return nil, 0, fmt.Errorf("notifications: read restricted modes: %w", err)
	}

	kept := make([]uuid.UUID, 0, len(recipients))
	for i, r := range recipients {
		prefs, ok := res.GetPreferences()[ids[i]]
		if ok && !prefs.GetRestrictedMode() {
			kept = append(kept, r)
		}
	}

	dropped := len(recipients) - len(kept)
	filtered(ctx, models.KindVideoPublished, "restricted_mode", dropped)

	return kept, dropped, nil
}

// ageRestricted reports whether the job's video is age-restricted now, asking
// video once per claim. The flag is read rather than taken from
// video.published, so a creator who marks the video between publication and
// fan-out is honoured. A video that video no longer holds is not treated as
// restricted: it is being deleted, and its video.deleted cancels the fan-out
// and removes what was sent.
func (s *Service) ageRestricted(ctx context.Context, j *Job) (bool, error) {
	if j.ageRestricted != nil {
		return *j.ageRestricted, nil
	}

	res, err := s.ports.Video.GetVideos(ctx,
		&videocontract.GetVideosRequest{VideoIds: []string{j.VideoID.String()}})
	if err != nil {
		return false, fmt.Errorf("notifications: read the published video: %w", err)
	}

	v, ok := res.GetVideos()[j.VideoID.String()]
	restricted := ok && v.GetAgeRestricted()
	j.ageRestricted = &restricted

	return restricted, nil
}
