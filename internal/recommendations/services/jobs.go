package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

const jobColumns = `id, job, coalesce(region, ''), state, coalesce(worker_id, ''),
	lease_expires_at, rows_written, coalesce(failure_reason, ''), queued_at, started_at,
	completed_at`

func scanJob(row interface{ Scan(...any) error }) (*models.Job, error) {
	var (
		j    models.Job
		kind string
	)
	err := row.Scan(pg.UUID(&j.ID), &kind, &j.Region, &j.State, &j.WorkerID, &j.LeaseExpiresAt,
		&j.RowsWritten, &j.FailureReason, &j.QueuedAt, &j.StartedAt, &j.CompletedAt)
	j.Kind = models.JobKind(kind)

	return &j, err
}

// EnqueueJob implements models.JobStore.
func (s *Store) EnqueueJob(
	ctx context.Context,
	kind models.JobKind,
	region string,
) (*models.Job, error) {
	job, err := scanJob(s.db.QueryRowContext(ctx, `insert into recommendation.jobs (id, job, region)
		values ($1, $2, nullif($3, '')) on conflict do nothing returning `+jobColumns,
		uuid.NewV7().String(), string(kind), region))
	if err == nil {
		return job, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("enqueue job: %w", err)
	}

	job, err = scanJob(s.db.QueryRowContext(ctx, `select `+jobColumns+` from recommendation.jobs
		where job = $1 and coalesce(region, '') = $2 and state in ('queued', 'leased', 'running')`,
		string(kind), region))
	if errors.Is(err, sql.ErrNoRows) {
		// It finished between the two statements; ask again.
		return s.EnqueueJob(ctx, kind, region)
	}
	if err != nil {
		return nil, fmt.Errorf("read pending job: %w", err)
	}

	return job, models.ErrJobActive
}

// LeaseJob implements models.JobStore.
func (s *Store) LeaseJob(
	ctx context.Context,
	worker string,
	lease time.Duration,
) (*models.Job, error) {
	job, err := scanJob(s.db.QueryRowContext(ctx, `update recommendation.jobs
		set state = 'running', worker_id = $1,
			lease_expires_at = now() + make_interval(secs => $2),
			started_at = now(), failure_reason = null
		where id = (select id from recommendation.jobs
			where state = 'queued'
				or (state in ('leased', 'running') and lease_expires_at < now())
			order by queued_at limit 1 for update skip locked)
		returning `+jobColumns, worker, lease.Seconds()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lease job: %w", err)
	}

	return job, nil
}

// FinishJob implements models.JobStore. A worker whose lease was taken over
// writes nothing.
func (s *Store) FinishJob(ctx context.Context, job *models.Job, rows int64, failure error) error {
	state, reason := "completed", sql.NullString{}
	if failure != nil {
		state, reason = "failed", sql.NullString{String: failure.Error(), Valid: true}
	}
	_, err := s.db.ExecContext(ctx, `update recommendation.jobs set state = $3, rows_written = $4,
		failure_reason = $5, completed_at = now(), lease_expires_at = null
		where id = $1 and worker_id = $2 and state = 'running'`,
		job.ID.String(), job.WorkerID, state, rows, reason)
	if err != nil {
		return fmt.Errorf("finish job: %w", err)
	}

	return nil
}

// RebuildTrending implements models.JobStore. Velocity is the time-decayed
// sum of views, and of likes weighted as several views, over the window,
// counted from rows rather than incremented: a redelivered event cannot
// inflate it. The global snapshot also writes each item's velocity.
func (s *Store) RebuildTrending(ctx context.Context, region string, now time.Time) (int64, error) {
	t := s.config.Trending
	global := region == t.GlobalRegion
	var written int64

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		viewsFrom := `recommendation.views v`
		ratingsFrom := `recommendation.ratings r`
		if !global {
			viewsFrom += ` join recommendation.viewers w on w.viewer_id = v.viewer_id and w.region = $6`
			ratingsFrom += ` join recommendation.viewers w on w.viewer_id = r.viewer_id and w.region = $6`
		}
		args := []any{
			now, t.Window.Seconds(), t.HalfLife.Seconds(), t.LikeWeight,
			t.Window.Hours(),
		}
		if !global {
			args = append(args, region)
		}
		if _, err := tx.ExecContext(ctx, `create temp table scored on commit drop as
			with interactions as (
				select v.video_id, v.viewed_at as at, 1.0::float8 as w from `+viewsFrom+`
				where v.viewed_at > $1::timestamptz - make_interval(secs => $2)
					and v.viewed_at <= $1::timestamptz
				union all
				select r.video_id, r.rated_at, $4::float8 from `+ratingsFrom+`
				where r.rating = 'like' and r.rated_at > $1::timestamptz - make_interval(secs => $2)
					and r.rated_at <= $1::timestamptz)
			select x.video_id, coalesce(i.category_id, '`+nilUUID.String()+`'::uuid) as category_id,
				sum(`+decayed("x.w", "x.at", "$1", "$3")+`) as score,
				sum(x.w) / $5::float8 as velocity
			from interactions x join recommendation.items i on i.video_id = x.video_id and i.in_pool
			group by x.video_id, i.category_id`, args...); err != nil {
			return fmt.Errorf("score trending: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `delete from recommendation.trending_snapshots
			where region = $1`, region); err != nil {
			return fmt.Errorf("clear snapshot: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `insert into recommendation.trending_snapshots
			(region, category_id, computed_at)
			select $1::text, '`+nilUUID.String()+`'::uuid, $2::timestamptz
			union select distinct $1::text, category_id, $2::timestamptz from scored
			where category_id <> '`+nilUUID.String()+`'::uuid`, region, now); err != nil {
			return fmt.Errorf("write snapshots: %w", err)
		}

		res, err := tx.ExecContext(ctx, `insert into recommendation.trending
			(region, category_id, rank, video_id, score, velocity)
			select $1::text, '`+nilUUID.String()+`'::uuid, rank, video_id, score, velocity from (
				select *, row_number() over (order by score desc, video_id desc) as rank from scored
			) o where rank <= $2::int
			union all
			select $1::text, category_id, rank, video_id, score, velocity from (
				select *, row_number() over (partition by category_id
					order by score desc, video_id desc) as rank
				from scored where category_id <> '`+nilUUID.String()+`'::uuid
			) c where rank <= $2`, region, t.Size)
		if err != nil {
			return fmt.Errorf("write trending: %w", err)
		}
		written, _ = res.RowsAffected()

		if !global {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `update recommendation.items i set velocity = 0
			where velocity <> 0 and not exists (select 1 from scored s where s.video_id = i.video_id)`); err != nil {
			return fmt.Errorf("reset velocity: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `update recommendation.items i set velocity = s.velocity
			from scored s where s.video_id = i.video_id`); err != nil {
			return fmt.Errorf("write velocity: %w", err)
		}

		return nil
	})

	return written, err
}

// RebuildCovisitation implements models.JobStore. Two videos are co-watched
// when one viewer watched both within the configured window; a pair's
// strength is how many viewers did. Each video keeps only its strongest few,
// because the full matrix grows quadratically.
func (s *Store) RebuildCovisitation(ctx context.Context, now time.Time) (int64, error) {
	c := s.config.Covisitation
	var written int64

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `delete from recommendation.covisitation`); err != nil {
			return fmt.Errorf("clear covisitation: %w", err)
		}
		res, err := tx.ExecContext(ctx, `insert into recommendation.covisitation
			(video_id, related_id, strength)
			select video_id, related_id, strength from (
				select video_id, related_id, strength, row_number() over (
					partition by video_id order by strength desc, related_id desc) as rank
				from (
					select a.video_id, b.video_id as related_id,
						count(distinct a.viewer_key)::float8 as strength
					from recommendation.views a
					join recommendation.views b on b.viewer_key = a.viewer_key
						and b.video_id <> a.video_id
						and b.viewed_at between a.viewed_at - make_interval(secs => $3)
							and a.viewed_at + make_interval(secs => $3)
					where a.viewed_at > $1::timestamptz - make_interval(secs => $2)
						and b.viewed_at > $1::timestamptz - make_interval(secs => $2)
					group by a.video_id, b.video_id
				) pairs
			) ranked where rank <= $4`,
			now, c.Lookback.Seconds(), c.Window.Seconds(), c.TopK)
		if err != nil {
			return fmt.Errorf("rebuild covisitation: %w", err)
		}
		written, _ = res.RowsAffected()

		return nil
	})

	return written, err
}

// Decay implements models.JobStore. Weights are decayed on every read
// anyway; rewriting them to now lets a faded interest be forgotten, which
// keeps the model bounded in time as well as in size. It also drops views,
// ratings and finished jobs past their retention.
func (s *Store) Decay(ctx context.Context, now time.Time) (int64, error) {
	sig := s.config.Signals
	var total int64

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		steps := []struct {
			query string
			args  []any
		}{
			{
				`update recommendation.affinities set weight = ` +
					decayed("weight", "ref_at", "$1", "$2") + `, ref_at = $1 where ref_at < $1`,
				[]any{now, sig.HalfLife.Seconds()},
			},
			{`delete from recommendation.affinities where weight < $1`, []any{sig.MinWeight}},
			{
				`delete from recommendation.views
				where viewed_at < $1::timestamptz - make_interval(secs => $2)`,
				[]any{now, sig.ViewRetention.Seconds()},
			},
			{
				`delete from recommendation.ratings
				where rated_at < $1::timestamptz - make_interval(secs => $2)`,
				[]any{now, max(sig.ViewRetention, s.config.Trending.Window).Seconds()},
			},
			{
				`delete from recommendation.jobs where state in ('completed', 'failed')
				and completed_at < $1::timestamptz - make_interval(secs => $2)`,
				[]any{now, s.config.Jobs.Retention.Seconds()},
			},
		}
		for _, step := range steps {
			res, err := tx.ExecContext(ctx, step.query, step.args...)
			if err != nil {
				return fmt.Errorf("decay: %w", err)
			}
			n, _ := res.RowsAffected()
			total += n
		}

		return nil
	})

	return total, err
}
