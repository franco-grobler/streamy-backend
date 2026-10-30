package services

import (
	"context"
	"database/sql"
	"fmt"
	"time"
	"uuid"

	"github.com/lib/pq"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/comments/models"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// The consumers below run inside the transaction outbox.Consume opens, which
// also records the event_id, so a redelivery never reaches them.

// DeleteVideo applies a video.deleted: the video's comments go, with their
// ratings, reports and queue items, and a tombstone refuses a comment racing
// the cascade. No comment.deleted is announced: every consumer of it
// consumes video.deleted too.
func (s *Store) DeleteVideo(ctx context.Context, tx *sql.Tx, video uuid.UUID) error {
	for _, q := range []string{
		`insert into comments.deleted_videos (video_id) values ($1) on conflict do nothing`,
		// Replies first, so the parents' cascade has nothing left to find.
		`delete from comments.comments where video_id = $1 and parent_id is not null`,
		`delete from comments.comments where video_id = $1`,
		`delete from comments.video_counts where video_id = $1`,
		`delete from comments.videos where video_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, video.String()); err != nil {
			return fmt.Errorf("delete video: %w", err)
		}
	}

	return nil
}

// SetVisibility applies a video.visibility.changed. Delivery is unordered, so
// an event older than the one stored is ignored: a video made private and
// then public again ends up public whatever order the two arrive in.
func (s *Store) SetVisibility(
	ctx context.Context,
	tx *sql.Tx,
	video uuid.UUID,
	hidden bool,
	at time.Time,
) error {
	if _, err := tx.ExecContext(ctx, `
		insert into comments.videos as v (video_id, hidden, changed_at) values ($1, $2, $3)
		on conflict (video_id) do update set hidden = excluded.hidden, changed_at = excluded.changed_at
		where v.changed_at < excluded.changed_at`,
		video.String(), hidden, at,
	); err != nil {
		return fmt.Errorf("set visibility: %w", err)
	}

	return nil
}

// DeleteProfile applies a users.profile.deleted: the user's comments are
// removed — kept as deleted rows without text where others replied — with
// their ratings, reports and channel settings.
//
// A data-modifying CTE's deletions are invisible to the rest of its
// statement, which is why the report cleanup below excludes the user's own
// reports explicitly rather than relying on them being gone.
//
// Each published comment removed is announced as comment.deleted, so that
// analytics' figures for the creators it was written to fall with it.
func (s *Store) DeleteProfile(
	ctx context.Context,
	tx *sql.Tx,
	user uuid.UUID,
	channels []uuid.UUID,
	at time.Time,
) error {
	if _, err := tx.ExecContext(ctx,
		`insert into comments.erased_users (user_id) values ($1) on conflict do nothing`,
		user.String(),
	); err != nil {
		return fmt.Errorf("erase user: %w", err)
	}

	if err := s.removeComments(ctx, tx, user, channels, at); err != nil {
		return err
	}

	if err := removeRatings(ctx, tx, user); err != nil {
		return err
	}

	// Their reports go, and a comment queued only on their reports leaves
	// the queue with them.
	if _, err := tx.ExecContext(ctx, `
		with gone as (
			delete from comments.reports where reporter_id = $1 returning comment_id
		)
		update comments.moderation_items m set decided_at = now(), decision = 'removed'
		where m.decided_at is null and m.reason = 'reported'
			and m.comment_id in (select comment_id from gone)
			and not exists (
				select 1 from comments.reports r
				where r.comment_id = m.comment_id and r.reporter_id <> $1
			)`,
		user.String(),
	); err != nil {
		return fmt.Errorf("delete reports: %w", err)
	}

	ids := pg.UUIDs(channels)
	for _, q := range []struct {
		sql string
		arg any
	}{
		{`delete from comments.channel_settings where channel_id = any($1::uuid[])`, ids},
		{`delete from comments.blocked_words where channel_id = any($1::uuid[])`, ids},
		{`delete from comments.blocked_channels
			where channel_id = any($1::uuid[]) or blocked_channel_id = any($1::uuid[])`, ids},
	} {
		if _, err := tx.ExecContext(ctx, q.sql, q.arg); err != nil {
			return fmt.Errorf("delete profile: %w", err)
		}
	}

	return nil
}

type removed struct {
	id, video, videoChannel uuid.UUID
	parent                  *uuid.UUID
}

func (s *Store) removeComments(
	ctx context.Context,
	tx *sql.Tx,
	user uuid.UUID,
	channels []uuid.UUID,
	at time.Time,
) error {
	rows, err := tx.QueryContext(ctx, `
		update comments.comments c set state = 'deleted', text = '', pinned = false,
			updated_at = now()
		from (
			select id, state from comments.comments
			where (author_user_id = $1 or author_channel_id = any($2::uuid[]))
				and state <> 'deleted'
			for update
		) p
		where c.id = p.id
		returning c.id, c.video_id, c.video_channel_id, c.parent_id, p.state`,
		user.String(), pg.UUIDs(channels),
	)
	if err != nil {
		return fmt.Errorf("delete comments: %w", err)
	}

	var (
		all       []uuid.UUID
		published []removed
	)
	for rows.Next() {
		var (
			r     removed
			state string
		)
		if err := rows.Scan(pg.UUID(&r.id), pg.UUID(&r.video), pg.UUID(&r.videoChannel),
			pg.NullUUID(&r.parent), &state); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan deleted comment: %w", err)
		}
		all = append(all, r.id)
		if models.State(state) == models.StatePublished {
			published = append(published, r)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("delete comments: %w", err)
	}
	if len(all) == 0 {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		update comments.moderation_items set decided_at = now(), decision = 'removed'
		where comment_id = any($1::uuid[]) and decided_at is null`,
		pg.UUIDs(all),
	); err != nil {
		return fmt.Errorf("close moderation items: %w", err)
	}

	// One decrement per published comment, aggregated so each counter row is
	// updated once.
	var videos, parents []uuid.UUID
	for _, r := range published {
		videos = append(videos, r.video)
		if r.parent != nil {
			parents = append(parents, *r.parent)
		}
	}
	for _, q := range []struct {
		sql string
		ids []uuid.UUID
	}{
		{`update comments.video_counts n set total = n.total - d.n
			from (select id, count(*) as n from unnest($1::uuid[]) as id group by id) d
			where n.video_id = d.id`, videos},
		{`update comments.comments c set reply_count = c.reply_count - d.n
			from (select id, count(*) as n from unnest($1::uuid[]) as id group by id) d
			where c.id = d.id`, parents},
	} {
		if len(q.ids) == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, q.sql, pg.UUIDs(q.ids)); err != nil {
			return fmt.Errorf("move counts for deleted comments: %w", err)
		}
	}

	for _, r := range published {
		if err := s.outbox.Enqueue(ctx, tx, commentscontract.SubjectCommentDeleted,
			&commentscontract.CommentsCommentDeleted{
				CommentId:      r.id.String(),
				VideoId:        r.video.String(),
				VideoChannelId: r.videoChannel.String(),
				OccurredAt:     timestamppb.New(at),
			}); err != nil {
			return err
		}
	}

	return nil
}

func removeRatings(ctx context.Context, tx *sql.Tx, user uuid.UUID) error {
	rows, err := tx.QueryContext(ctx,
		`delete from comments.comment_ratings where user_id = $1 returning comment_id, rating`,
		user.String(),
	)
	if err != nil {
		return fmt.Errorf("delete comment ratings: %w", err)
	}

	var (
		ids             []uuid.UUID
		likes, dislikes []int64
	)
	for rows.Next() {
		var (
			id     uuid.UUID
			rating string
		)
		if err := rows.Scan(pg.UUID(&id), &rating); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan comment rating: %w", err)
		}
		l, d := delta(models.Rating(rating), models.RatingNone)
		ids, likes, dislikes = append(ids, id), append(likes, l), append(dislikes, d)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("delete comment ratings: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		update comments.comments c set likes = c.likes + d.likes, dislikes = c.dislikes + d.dislikes
		from unnest($1::uuid[], $2::bigint[], $3::bigint[]) as d (id, likes, dislikes)
		where c.id = d.id`,
		pg.UUIDs(ids), pq.Int64Array(likes), pq.Int64Array(dislikes),
	); err != nil {
		return fmt.Errorf("move counters for deleted comment ratings: %w", err)
	}

	return nil
}
