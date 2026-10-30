package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// occurredAt is when the event's change happened: the payload's own
// timestamp, or the envelope's when the payload carries none.
func occurredAt(ts *timestamppb.Timestamp, msg bus.Message) time.Time {
	if ts != nil && ts.IsValid() && !ts.AsTime().IsZero() {
		return ts.AsTime().UTC().Truncate(time.Microsecond)
	}

	return msg.OccurredAt.UTC().Truncate(time.Microsecond)
}

// videoState is what the projection knows of a video.
type videoState string

const (
	stateAvailable videoState = "available"
	statePrivate   videoState = "private"
	stateDeleted   videoState = "deleted"
)

// setVideoState records a video's availability as of at. An event older than
// the one last applied is discarded, so a video made private and then public
// again ends up public whatever order the two arrive in. Deletion is terminal:
// nothing after it, nor any older event, restores the video.
func (s *Service) setVideoState(
	ctx context.Context,
	tx *sql.Tx,
	subject, rawID string,
	state videoState,
	at time.Time,
) error {
	id, ok := parseID(rawID)
	if !ok {
		s.logger.WarnContext(ctx, "video event names no valid video", "subject", subject,
			"video_id", rawID)
		return nil
	}

	res, err := tx.ExecContext(ctx, `insert into playlist.video_states (video_id, state, event_at)
		values ($1, $2, $3)
		on conflict (video_id) do update set state = excluded.state, event_at = excluded.event_at
		where playlist.video_states.state <> 'deleted'
			and (excluded.state = 'deleted' or playlist.video_states.event_at < excluded.event_at)`,
		id.String(), string(state), at)
	if err != nil {
		return fmt.Errorf("playlists: record video state: %w", err)
	}

	if n, _ := res.RowsAffected(); n == 0 {
		s.logger.DebugContext(ctx, "ignoring a stale video event", "subject", subject,
			"video_id", rawID, "occurred_at", at)
	}

	return nil
}

// OnVideoDeleted marks the video unavailable in every playlist. Its items are
// retained and marked, as the API documents for an item whose video has gone,
// so a user can see what was removed rather than finding it silently missing.
func (s *Service) OnVideoDeleted(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoDeleted,
) error {
	return s.setVideoState(ctx, tx, msg.Subject, p.GetVideoId(), stateDeleted,
		occurredAt(p.GetOccurredAt(), msg))
}

// OnVideoVisibilityChanged marks a video's items unavailable when it is made
// private, and restores them, in place, when it is shown again.
func (s *Service) OnVideoVisibilityChanged(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoVisibilityChanged,
) error {
	var state videoState
	switch p.GetCurrent() {
	case videocontract.Visibility_VISIBILITY_PRIVATE:
		state = statePrivate
	case videocontract.Visibility_VISIBILITY_PUBLIC, videocontract.Visibility_VISIBILITY_UNLISTED:
		state = stateAvailable
	default:
		s.logger.WarnContext(
			ctx,
			"visibility event without a visibility",
			"video_id",
			p.GetVideoId(),
		)
		return nil
	}

	return s.setVideoState(ctx, tx, msg.Subject, p.GetVideoId(), state,
		occurredAt(p.GetOccurredAt(), msg))
}

// OnRatingChanged maintains Liked Videos: a like puts the video at the front,
// newest first, and anything else takes it out. The newest rating applied per
// viewer and video is kept, so a like and an unlike arriving out of order
// settle on the later one.
func (s *Service) OnRatingChanged(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *engagementcontract.EngagementRatingChanged,
) error {
	viewer, okViewer := parseID(p.GetViewerId())
	video, okVideo := parseID(p.GetVideoId())
	if !okViewer || !okVideo {
		s.logger.WarnContext(ctx, "rating event names no valid viewer or video",
			"viewer_id", p.GetViewerId(), "video_id", p.GetVideoId())
		return nil
	}

	at := occurredAt(p.GetOccurredAt(), msg)
	liked := p.GetCurrent() == engagementcontract.Rating_RATING_LIKE

	var applied bool
	err := tx.QueryRowContext(ctx, `insert into playlist.ratings (viewer_id, video_id, liked, event_at)
		values ($1, $2, $3, $4)
		on conflict (viewer_id, video_id) do update
			set liked = excluded.liked, event_at = excluded.event_at
			where playlist.ratings.event_at < excluded.event_at
		returning true`, viewer.String(), video.String(), liked, at).
		Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		s.logger.DebugContext(ctx, "ignoring a stale rating", "viewer_id", p.GetViewerId(),
			"video_id", p.GetVideoId(), "occurred_at", at)
		return nil
	}
	if err != nil {
		return fmt.Errorf("playlists: record rating: %w", err)
	}

	list, err := s.systemPlaylist(ctx, tx, viewer, models.KindLiked, true)
	if err != nil {
		return err
	}

	if liked {
		if _, added, err := s.insertItem(ctx, tx, list, video, atFront); err != nil {
			return err
		} else if added {
			s.countAdded(ctx, models.KindLiked)
		}
	} else if _, err := s.deleteItems(ctx, tx, list, `video_id = $2`, video.String()); err != nil {
		return err
	}

	s.metrics.projectionLag.Record(ctx, s.now().Sub(at).Seconds())

	return nil
}

// OnProfileDeleted deletes the user's playlists, system ones included, and the
// ratings behind their Liked Videos. Each user playlist's deletion is
// announced, so search drops it too.
func (s *Service) OnProfileDeleted(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *userscontract.UsersProfileDeleted,
) error {
	user, ok := parseID(p.GetUserId())
	if !ok {
		s.logger.WarnContext(ctx, "profile deletion names no valid user", "user_id", p.GetUserId())
		return nil
	}

	deleted, err := queryPlaylists(ctx, tx, `delete from playlist.playlists p where p.owner_id = $1
		returning `+playlistColumns, user.String())
	if err != nil {
		return err
	}

	for _, pl := range deleted {
		if err := s.enqueueChanged(
			ctx,
			tx,
			pl,
			playlistscontract.Change_CHANGE_DELETED,
		); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`delete from playlist.ratings where viewer_id = $1`, user.String()); err != nil {
		return fmt.Errorf("playlists: delete ratings: %w", err)
	}

	if len(deleted) > 0 {
		s.logger.InfoContext(ctx, "deleted a removed user's playlists",
			"user_id", p.GetUserId(), "playlists", len(deleted))
	}

	return nil
}
