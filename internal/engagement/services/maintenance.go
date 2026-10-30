package services

import (
	"context"
	"fmt"
	"time"

	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
)

// Reconcile recomputes the like, dislike and subscriber counters from their
// source rows and returns how far the stored counters are from them. It
// corrects nothing: a counter that silently repaired itself would hide the
// delivery bug that made it drift.
//
// Views have no source rows to recompute from — anonymous views leave no
// trace but the counter — so they are guarded by the dedupe table alone.
func (s *Store) Reconcile(ctx context.Context) (models.Drift, error) {
	var d models.Drift

	if err := s.db.QueryRowContext(ctx, `
		select
			coalesce(sum(abs(coalesce(c.likes, 0) - coalesce(r.likes, 0))), 0)::bigint,
			coalesce(sum(abs(coalesce(c.dislikes, 0) - coalesce(r.dislikes, 0))), 0)::bigint
		from engagement.video_counters c
		full join (
			select video_id,
				count(*) filter (where rating = 'like') as likes,
				count(*) filter (where rating = 'dislike') as dislikes
			from engagement.ratings group by video_id
		) r on r.video_id = c.video_id`,
	).Scan(&d.Likes, &d.Dislikes); err != nil {
		return models.Drift{}, fmt.Errorf("reconcile ratings: %w", err)
	}

	if err := s.db.QueryRowContext(ctx, `
		select coalesce(sum(abs(coalesce(c.subscribers, 0) - coalesce(s.n, 0))), 0)::bigint
		from engagement.channel_counters c
		full join (
			select channel_id, count(*) as n from engagement.subscriptions group by channel_id
		) s on s.channel_id = c.channel_id`,
	).Scan(&d.Subscribers); err != nil {
		return models.Drift{}, fmt.Errorf("reconcile subscribers: %w", err)
	}

	return d, nil
}

// Retention is how long the sweep keeps each kind of row.
type Retention struct {
	// History is the rolling window of watch history.
	History time.Duration
	// Dedupe covers processed event ids and the tombstones of deleted
	// videos and erased users.
	Dedupe time.Duration
	// Batch is the most rows one table loses per sweep.
	Batch int
}

// Sweep prunes rows older than their retention, at most r.Batch per table,
// and returns how many it removed.
func (s *Store) Sweep(ctx context.Context, now time.Time, r Retention) (int64, error) {
	var total int64

	for _, t := range []struct {
		table, column string
		cutoff        time.Time
	}{
		{"engagement.history", "watched_at", now.Add(-r.History)},
		{"engagement.processed_events", "processed_at", now.Add(-r.Dedupe)},
		{"engagement.deleted_videos", "deleted_at", now.Add(-r.Dedupe)},
		{"engagement.erased_users", "erased_at", now.Add(-r.Dedupe)},
	} {
		// The names are constants above, never input.
		res, err := s.db.ExecContext(ctx, `
			delete from `+t.table+` where ctid = any(array(
				select ctid from `+t.table+` where `+t.column+` < $1 limit $2
			))`,
			t.cutoff, r.Batch,
		)
		if err != nil {
			return total, fmt.Errorf("sweep %s: %w", t.table, err)
		}
		n, _ := res.RowsAffected()
		total += n
	}

	return total, nil
}
