package services

import (
	"context"
	"database/sql"
	"fmt"
	"time"
	"uuid"

	"github.com/lib/pq"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/engagement"
	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// The consumers below run inside the transaction outbox.Consume opens, which
// also records the event_id. A redelivery is therefore dropped before it
// reaches them, and an increment is applied once however often its event is
// delivered.

// RecordView applies a playback.view.recorded: the video's and the channel's
// view counters, and the viewer's history.
func (s *Store) RecordView(ctx context.Context, tx *sql.Tx, v models.View) error {
	// A view delivered after the video's deletion would otherwise bring its
	// counters and history back.
	var deleted bool
	if err := tx.QueryRowContext(ctx,
		`select exists (select 1 from engagement.deleted_videos where video_id = $1)`,
		v.VideoID.String(),
	).Scan(&deleted); err != nil {
		return fmt.Errorf("check deleted video: %w", err)
	}
	if deleted {
		return nil
	}

	if err := moveVideoCounters(ctx, tx, v.VideoID, 1, 0, 0); err != nil {
		return err
	}
	if v.ChannelID != nil {
		if err := moveChannelCounters(ctx, tx, *v.ChannelID, 0, 1); err != nil {
			return err
		}
	}

	if v.ViewerID == nil || !v.RecordHistory {
		return nil
	}

	start := time.Now()
	defer func() {
		engagement.HistoryWriteDuration.Record(ctx, time.Since(start).Seconds())
	}()

	// One statement: nothing for an erased viewer, one who has paused
	// history, or a view older than their last clear; otherwise the entry
	// moves to the latest time it was watched, whatever order views arrive.
	if _, err := tx.ExecContext(ctx, `
		insert into engagement.history as h (viewer_id, video_id, watched_at)
		select $1, $2, $3
		where not exists (select 1 from engagement.erased_users where user_id = $1)
			and not exists (
				select 1 from engagement.history_settings
				where viewer_id = $1 and (paused or cleared_at >= $3)
			)
		on conflict (viewer_id, video_id) do update
			set watched_at = greatest(h.watched_at, excluded.watched_at)`,
		v.ViewerID.String(), v.VideoID.String(), v.OccurredAt,
	); err != nil {
		return fmt.Errorf("record history: %w", err)
	}

	return nil
}

// DeleteVideo applies a video.deleted: the video's ratings, history and
// counters go, and a tombstone stops a late view restoring them. The
// channel's total views keep the views the video earned.
func (s *Store) DeleteVideo(ctx context.Context, tx *sql.Tx, video uuid.UUID) error {
	for _, q := range []string{
		`insert into engagement.deleted_videos (video_id) values ($1) on conflict do nothing`,
		`delete from engagement.ratings where video_id = $1`,
		`delete from engagement.history where video_id = $1`,
		`delete from engagement.video_counters where video_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, video.String()); err != nil {
			return fmt.Errorf("delete video: %w", err)
		}
	}

	return nil
}

// DeleteProfile applies a users.profile.deleted: everything the viewer did,
// and the subscriptions to and counters of the channels they owned.
//
// The ratings and subscriptions the viewer held are removed through the
// counters they moved, and each is announced as it would be had the viewer
// undone it, so that analytics' figures for other creators fall with it.
// Subscriptions to the deleted channels are not announced: the channel is
// gone, and every consumer cascades on profile.deleted for it.
func (s *Store) DeleteProfile(ctx context.Context, tx *sql.Tx, p models.ProfileDeletion) error {
	user := p.UserID.String()
	now := timestamppb.New(p.OccurredAt)

	if _, err := tx.ExecContext(ctx,
		`insert into engagement.erased_users (user_id) values ($1) on conflict do nothing`, user,
	); err != nil {
		return fmt.Errorf("erase user: %w", err)
	}

	if err := s.removeRatings(ctx, tx, p.UserID, now); err != nil {
		return err
	}

	if err := s.removeSubscriptions(ctx, tx, p.UserID, now); err != nil {
		return err
	}

	channels := pg.UUIDs(p.ChannelIDs)
	for _, q := range []struct {
		sql string
		arg any
	}{
		{`delete from engagement.subscriptions where channel_id = any($1::uuid[])`, channels},
		{`delete from engagement.channel_counters where channel_id = any($1::uuid[])`, channels},
		{`delete from engagement.history where viewer_id = $1`, user},
		{`delete from engagement.history_settings where viewer_id = $1`, user},
	} {
		if _, err := tx.ExecContext(ctx, q.sql, q.arg); err != nil {
			return fmt.Errorf("delete profile: %w", err)
		}
	}

	return nil
}

func (s *Store) removeRatings(
	ctx context.Context,
	tx *sql.Tx,
	user uuid.UUID,
	at *timestamppb.Timestamp,
) error {
	rows, err := tx.QueryContext(ctx,
		`delete from engagement.ratings where viewer_id = $1 returning video_id, rating`,
		user.String(),
	)
	if err != nil {
		return fmt.Errorf("delete ratings: %w", err)
	}

	var (
		videos          []uuid.UUID
		likes, dislikes []int64
		previous        []models.Rating
	)
	for rows.Next() {
		var (
			video  uuid.UUID
			rating string
		)
		if err := rows.Scan(pg.UUID(&video), &rating); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan rating: %w", err)
		}
		l, d := delta(models.Rating(rating), models.RatingNone)
		videos, likes, dislikes = append(videos, video), append(likes, l), append(dislikes, d)
		previous = append(previous, models.Rating(rating))
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("delete ratings: %w", err)
	}
	if len(videos) == 0 {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		update engagement.video_counters c set
			likes = c.likes + d.likes,
			dislikes = c.dislikes + d.dislikes
		from unnest($1::uuid[], $2::bigint[], $3::bigint[]) as d (video_id, likes, dislikes)
		where c.video_id = d.video_id`,
		pg.UUIDs(videos), pq.Int64Array(likes), pq.Int64Array(dislikes),
	); err != nil {
		return fmt.Errorf("move counters for deleted ratings: %w", err)
	}

	for i, video := range videos {
		if err := s.outbox.Enqueue(ctx, tx, engagementcontract.SubjectRatingChanged,
			&engagementcontract.EngagementRatingChanged{
				VideoId:    video.String(),
				ViewerId:   user.String(),
				Previous:   ContractRating(previous[i]),
				Current:    engagementcontract.Rating_RATING_NONE,
				OccurredAt: at,
			}); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) removeSubscriptions(
	ctx context.Context,
	tx *sql.Tx,
	user uuid.UUID,
	at *timestamppb.Timestamp,
) error {
	rows, err := tx.QueryContext(ctx,
		`delete from engagement.subscriptions where subscriber_id = $1 returning channel_id`,
		user.String(),
	)
	if err != nil {
		return fmt.Errorf("delete subscriptions: %w", err)
	}

	var channels []uuid.UUID
	for rows.Next() {
		var c uuid.UUID
		if err := rows.Scan(pg.UUID(&c)); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan subscription: %w", err)
		}
		channels = append(channels, c)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("delete subscriptions: %w", err)
	}
	if len(channels) == 0 {
		return nil
	}

	// A viewer subscribes to a channel at most once, so each channel loses
	// exactly one.
	if _, err := tx.ExecContext(ctx, `
		update engagement.channel_counters set subscribers = subscribers - 1
		where channel_id = any($1::uuid[])`,
		pg.UUIDs(channels),
	); err != nil {
		return fmt.Errorf("move counters for deleted subscriptions: %w", err)
	}

	for _, c := range channels {
		if err := s.outbox.Enqueue(ctx, tx, engagementcontract.SubjectSubscriptionDeleted,
			&engagementcontract.EngagementSubscriptionDeleted{
				ChannelId:    c.String(),
				SubscriberId: user.String(),
				OccurredAt:   at,
			}); err != nil {
			return err
		}
	}

	return nil
}
