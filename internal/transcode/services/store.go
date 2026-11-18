package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/lib/pq"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Store is the transcode schema in Postgres. It implements models.JobStore,
// models.Worker and models.Purger.
type Store struct {
	db *sql.DB
	ob *outbox.Outbox
}

var (
	_ models.JobStore = (*Store)(nil)
	_ models.Worker   = (*Store)(nil)
	_ models.Purger   = (*Store)(nil)
)

// NewStore returns the store over db, publishing through ob.
func NewStore(db *sql.DB, ob *outbox.Outbox) *Store {
	return &Store{db: db, ob: ob}
}

// activeStates are the states a worker holds a lease in.
const activeStates = `('leased', 'probing', 'encoding', 'packaging')`

const jobColumns = `j.id, j.video_id, j.channel_id, j.source_key, j.profiles, j.state,
	j.progress, j.attempts, j.max_attempts, coalesce(j.worker_id, ''), j.lease_expires_at,
	coalesce(j.failure_reason, ''), j.probe, j.trace_header,
	coalesce(j.hls_manifest_key, ''), coalesce(j.dash_manifest_key, ''),
	j.queued_at, j.leased_at, j.started_at, j.completed_at, j.created_at, j.updated_at`

type scanner interface {
	Scan(dest ...any) error
}

func scanJob(row scanner) (*models.Job, error) {
	var (
		j        models.Job
		profiles pq.StringArray
		probe    []byte
		header   []byte
		state    string
	)

	err := row.Scan(pg.UUID(&j.ID), pg.UUID(&j.VideoID), pg.NullUUID(&j.ChannelID), &j.SourceKey,
		&profiles, &state, &j.Progress, &j.Attempts, &j.MaxAttempts, &j.WorkerID, &j.LeaseExpiry,
		&j.Failure, &probe, &header, &j.HLSManifestKey, &j.DASHManifestKey,
		&j.QueuedAt, &j.LeasedAt, &j.StartedAt, &j.CompletedAt, &j.CreatedAt, &j.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan job: %w", err)
	}

	j.State = models.JobState(state)
	j.Profiles = profiles
	if len(probe) > 0 {
		j.Probe = &models.MediaProbe{}
		if err := json.Unmarshal(probe, j.Probe); err != nil {
			return nil, fmt.Errorf("decode probe: %w", err)
		}
	}
	if err := json.Unmarshal(header, &j.TraceHeader); err != nil {
		return nil, fmt.Errorf("decode trace header: %w", err)
	}

	return &j, nil
}

func scanJobs(rows *sql.Rows) ([]models.Job, error) {
	defer func() { _ = rows.Close() }()

	var jobs []models.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, *j)
	}

	return jobs, rows.Err()
}

// inTx runs fn in tx when there is one, or in a transaction of its own.
func (s *Store) inTx(ctx context.Context, tx *sql.Tx, fn func(tx *sql.Tx) error) error {
	if tx != nil {
		return fn(tx)
	}

	return pg.InTx(ctx, s.db, fn)
}

// Enqueue implements models.JobStore.
func (s *Store) Enqueue(
	ctx context.Context,
	tx *sql.Tx,
	n models.NewJob,
) (*models.Job, bool, error) {
	var (
		job     *models.Job
		created bool
	)

	err := s.inTx(ctx, tx, func(tx *sql.Tx) error {
		var deleted bool
		if err := tx.QueryRowContext(ctx,
			`select exists (select 1 from transcode.deleted_videos where video_id = $1)`,
			n.VideoID.String()).Scan(&deleted); err != nil {
			return fmt.Errorf("check deleted video: %w", err)
		}
		if deleted {
			return models.ErrVideoDeleted
		}

		// A live job is returned whether or not the caller forces: a video
		// has at most one. Without force, any job at all is returned.
		filter := `and j.state not in ('completed', 'failed')`
		if !n.Force {
			filter = ""
		}
		existing, err := scanJob(tx.QueryRowContext(ctx, `select `+jobColumns+`
			from transcode.jobs j where j.video_id = $1 `+filter+`
			order by j.created_at desc limit 1`, n.VideoID.String()))
		if err == nil {
			job = existing
			return nil
		}
		if !errors.Is(err, models.ErrNotFound) {
			return err
		}

		header, err := json.Marshal(nonNil(n.TraceHeader))
		if err != nil {
			return fmt.Errorf("encode trace header: %w", err)
		}

		job, err = scanJob(tx.QueryRowContext(ctx, `insert into transcode.jobs as j
			(id, video_id, channel_id, source_key, profiles, max_attempts, trace_header)
			values ($1, $2, $3, $4, $5, $6, $7)
			on conflict (video_id) where state not in ('completed', 'failed') do nothing
			returning `+jobColumns,
			uuid.NewV7().String(), n.VideoID.String(), pg.Nullable(n.ChannelID), n.SourceKey,
			textArray(n.Profiles), n.MaxAttempts, pg.JSON(header)))
		if errors.Is(err, models.ErrNotFound) {
			// A concurrent delivery created the live job first.
			job, err = scanJob(tx.QueryRowContext(ctx, `select `+jobColumns+`
				from transcode.jobs j where j.video_id = $1
				and j.state not in ('completed', 'failed')`, n.VideoID.String()))
			return err
		}
		created = err == nil

		return err
	})

	return job, created, err
}

// textArray is a text[] argument; a nil slice is an empty array, not NULL.
func textArray(v []string) pq.StringArray {
	if v == nil {
		return pq.StringArray{}
	}

	return pq.StringArray(v)
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}

	return m
}

// Get implements models.JobStore.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (*models.Job, error) {
	job, err := scanJob(s.db.QueryRowContext(ctx,
		`select `+jobColumns+` from transcode.jobs j where j.id = $1`, id.String()))
	if err != nil {
		return nil, err
	}

	if job.Tasks, err = s.tasks(ctx, s.db, job.ID); err != nil {
		return nil, err
	}
	if job.Renditions, err = s.renditions(ctx, s.db, job.ID); err != nil {
		return nil, err
	}

	return job, nil
}

// Latest implements models.JobStore.
func (s *Store) Latest(ctx context.Context, videoID uuid.UUID) (*models.Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `select `+jobColumns+`
		from transcode.jobs j where j.video_id = $1
		order by j.created_at desc, j.id desc limit 1`, videoID.String()))
}

// LatestCompleted implements models.JobStore.
func (s *Store) LatestCompleted(ctx context.Context, videoID uuid.UUID) (*models.Job, error) {
	job, err := scanJob(s.db.QueryRowContext(ctx, `select `+jobColumns+`
		from transcode.jobs j where j.video_id = $1 and j.state = 'completed'
		order by j.completed_at desc, j.id desc limit 1`, videoID.String()))
	if err != nil {
		return nil, err
	}

	job.Renditions, err = s.renditions(ctx, s.db, job.ID)

	return job, err
}

func (s *Store) tasks(ctx context.Context, q pg.Querier, jobID uuid.UUID) ([]models.Task, error) {
	rows, err := q.QueryContext(ctx, `select id, job_id, profile, state, progress, attempts,
		coalesce(failure_reason, ''), started_at, completed_at
		from transcode.tasks where job_id = $1 order by id`, jobID.String())
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var tasks []models.Task
	for rows.Next() {
		var (
			t     models.Task
			state string
		)
		if err := rows.Scan(pg.UUID(&t.ID), pg.UUID(&t.JobID), &t.Profile, &state, &t.Progress,
			&t.Attempts, &t.Failure, &t.StartedAt, &t.CompletedAt); err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		t.State = models.TaskState(state)
		tasks = append(tasks, t)
	}

	return tasks, rows.Err()
}

// Renditions implements models.Worker.
func (s *Store) Renditions(ctx context.Context, jobID uuid.UUID) ([]models.Rendition, error) {
	return s.renditions(ctx, s.db, jobID)
}

func (s *Store) renditions(
	ctx context.Context,
	q pg.Querier,
	jobID uuid.UUID,
) ([]models.Rendition, error) {
	rows, err := q.QueryContext(ctx, `select id, job_id, profile, width, height, bitrate_bps,
		video_codec, audio_codec, codecs, object_key, duration_seconds, size_bytes
		from transcode.renditions where job_id = $1 order by height, bitrate_bps`, jobID.String())
	if err != nil {
		return nil, fmt.Errorf("list renditions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.Rendition
	for rows.Next() {
		var r models.Rendition
		if err := rows.Scan(pg.UUID(&r.ID), pg.UUID(&r.JobID), &r.Profile, &r.Width, &r.Height,
			&r.BitrateBps, &r.VideoCodec, &r.AudioCodec, &r.Codecs, &r.ObjectKey,
			&r.DurationSeconds, &r.SizeBytes); err != nil {
			return nil, fmt.Errorf("scan rendition: %w", err)
		}
		out = append(out, r)
	}

	return out, rows.Err()
}

// Cancel implements models.JobStore. The job fails with reason and
// job.failed is published, so video shows the creator why. A worker holding
// the lease notices on its next renewal and stops.
func (s *Store) Cancel(ctx context.Context, id uuid.UUID, reason string) (*models.Job, error) {
	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		job, err := scanJob(tx.QueryRowContext(ctx,
			`select `+jobColumns+` from transcode.jobs j where j.id = $1 for update`, id.String()))
		if err != nil {
			return err
		}
		if job.State.Terminal() {
			return models.ErrFinished
		}

		return s.failJob(ctx, tx, job.ID, job.VideoID, reason, job.Attempts)
	})
	if err != nil {
		return nil, err
	}

	return s.Get(ctx, id)
}

func (s *Store) failJob(
	ctx context.Context,
	tx *sql.Tx,
	id, videoID uuid.UUID,
	reason string,
	attempts int,
) error {
	if _, err := tx.ExecContext(ctx, `update transcode.jobs set state = 'failed',
		failure_reason = $2, worker_id = null, lease_expires_at = null,
		completed_at = now(), updated_at = now() where id = $1`, id.String(), reason); err != nil {
		return fmt.Errorf("fail job: %w", err)
	}

	return s.ob.Enqueue(ctx, tx, contract.SubjectJobFailed, &contract.TranscodeJobFailed{
		JobId:      id.String(),
		VideoId:    videoID.String(),
		Reason:     reason,
		Attempts:   int32(attempts), //nolint:gosec // Bounded by max_attempts.
		OccurredAt: timestamppb.Now(),
	})
}

// Queue implements models.JobStore.
func (s *Store) Queue(ctx context.Context, limit int) (*models.Queue, error) {
	var q models.Queue
	if err := s.db.QueryRowContext(ctx, `select
		count(*) filter (where state = 'queued'),
		count(*) filter (where state in `+activeStates+`),
		min(queued_at) filter (where state = 'queued')
		from transcode.jobs where state not in ('completed', 'failed')`).
		Scan(&q.Depth, &q.InFlight, &q.OldestQueuedAt); err != nil {
		return nil, fmt.Errorf("summarise queue: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `select `+jobColumns+` from transcode.jobs j
		where j.state in `+activeStates+` order by j.leased_at desc limit $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list in-flight jobs: %w", err)
	}
	if q.Jobs, err = scanJobs(rows); err != nil {
		return nil, err
	}

	return &q, nil
}

// DepthByProfile implements models.JobStore.
func (s *Store) DepthByProfile(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `select p, count(*) from transcode.jobs, unnest(profiles) p
		where state = 'queued' group by p`)
	if err != nil {
		return nil, fmt.Errorf("queue depth: %w", err)
	}
	defer func() { _ = rows.Close() }()

	depth := map[string]int64{}
	for rows.Next() {
		var (
			profile string
			n       int64
		)
		if err := rows.Scan(&profile, &n); err != nil {
			return nil, fmt.Errorf("scan queue depth: %w", err)
		}
		depth[profile] = n
	}

	return depth, rows.Err()
}

// Lease implements models.Worker. FOR UPDATE SKIP LOCKED lets replicas share
// one queue: two workers never claim the same row.
func (s *Store) Lease(
	ctx context.Context,
	workerID string,
	lease time.Duration,
) (*models.Job, error) {
	var job *models.Job

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		job, err = scanJob(tx.QueryRowContext(ctx, `with next as (
				select id from transcode.jobs
				where state = 'queued' and not_before <= now()
				order by not_before, id limit 1 for update skip locked
			)
			update transcode.jobs j set state = 'leased', worker_id = $1,
				lease_expires_at = now() + make_interval(secs => $2),
				attempts = j.attempts + 1, leased_at = now(),
				started_at = coalesce(j.started_at, now()), updated_at = now()
			from next where j.id = next.id
			returning `+jobColumns, workerID, lease.Seconds()))
		if err != nil {
			return err
		}

		return s.ob.Enqueue(ctx, tx, contract.SubjectJobStarted, &contract.TranscodeJobStarted{
			JobId:      job.ID.String(),
			VideoId:    job.VideoID.String(),
			Attempt:    int32(job.Attempts), //nolint:gosec // Bounded by max_attempts.
			OccurredAt: timestamppb.Now(),
		})
	})
	if errors.Is(err, models.ErrNotFound) {
		return nil, nil
	}

	return job, err
}

// guard is the condition every write under a lease carries.
const guard = `id = $1 and worker_id = $2 and attempts = $3 and state in ` + activeStates

// lockLeased locks a job held by l, or reports ErrLeaseLost.
func lockLeased(ctx context.Context, tx *sql.Tx, l models.Lease) (*models.Job, error) {
	job, err := scanJob(tx.QueryRowContext(ctx, `select `+jobColumns+` from transcode.jobs j
		where `+guard+` for update`, l.JobID.String(), l.WorkerID, l.Attempt))
	if errors.Is(err, models.ErrNotFound) {
		return nil, models.ErrLeaseLost
	}

	return job, err
}

func leaseLost(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return models.ErrLeaseLost
	}

	return nil
}

// Renew implements models.Worker.
func (s *Store) Renew(ctx context.Context, l models.Lease, lease time.Duration) error {
	return leaseLost(s.db.ExecContext(ctx, `update transcode.jobs
		set lease_expires_at = now() + make_interval(secs => $4), updated_at = now()
		where `+guard, l.JobID.String(), l.WorkerID, l.Attempt, lease.Seconds()))
}

// Reap implements models.Worker.
func (s *Store) Reap(ctx context.Context) ([]models.Expired, error) {
	var expired []models.Expired

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `select id, video_id, attempts, max_attempts
			from transcode.jobs where state in `+activeStates+` and lease_expires_at < now()
			for update skip locked`)
		if err != nil {
			return fmt.Errorf("find expired leases: %w", err)
		}

		var found []struct {
			models.Expired
			max int
		}
		for rows.Next() {
			var e struct {
				models.Expired
				max int
			}
			if err := rows.Scan(
				pg.UUID(&e.JobID),
				pg.UUID(&e.VideoID),
				&e.Attempts,
				&e.max,
			); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan expired lease: %w", err)
			}
			found = append(found, e)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		for _, e := range found {
			if e.Attempts >= e.max {
				reason := fmt.Sprintf("the worker was lost on each of %d attempts", e.Attempts)
				if err := s.failJob(ctx, tx, e.JobID, e.VideoID, reason, e.Attempts); err != nil {
					return err
				}
			} else if _, err := tx.ExecContext(ctx, `update transcode.jobs set state = 'queued',
				worker_id = null, lease_expires_at = null, queued_at = now(), not_before = now(),
				updated_at = now() where id = $1`, e.JobID.String()); err != nil {
				return fmt.Errorf("requeue expired job: %w", err)
			}
			e.Requeued = e.Attempts < e.max
			expired = append(expired, e.Expired)
		}

		return nil
	})

	return expired, err
}

// SetState implements models.Worker.
func (s *Store) SetState(
	ctx context.Context,
	l models.Lease,
	state models.JobState,
	progress float32,
) error {
	return leaseLost(s.db.ExecContext(ctx, `update transcode.jobs set state = $4, progress = $5,
		updated_at = now() where `+guard, l.JobID.String(), l.WorkerID, l.Attempt, string(state), progress))
}

// SetProbe implements models.Worker.
func (s *Store) SetProbe(
	ctx context.Context, l models.Lease, probe models.MediaProbe, profiles []string,
) ([]models.Task, error) {
	var tasks []models.Task

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := lockLeased(ctx, tx, l); err != nil {
			return err
		}

		encoded, err := json.Marshal(probe)
		if err != nil {
			return fmt.Errorf("encode probe: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `update transcode.jobs set probe = $2, profiles = $3,
			state = 'encoding', updated_at = now() where id = $1`,
			l.JobID.String(), pg.JSON(encoded), textArray(profiles)); err != nil {
			return fmt.Errorf("record probe: %w", err)
		}

		for _, p := range profiles {
			if _, err := tx.ExecContext(ctx, `insert into transcode.tasks (id, job_id, profile)
				values ($1, $2, $3) on conflict (job_id, profile) do nothing`,
				uuid.NewV7().String(), l.JobID.String(), p); err != nil {
				return fmt.Errorf("create task: %w", err)
			}
		}

		tasks, err = s.tasks(ctx, tx, l.JobID)

		return err
	})

	return tasks, err
}

// Progress implements models.Worker.
func (s *Store) Progress(
	ctx context.Context, l models.Lease, state models.JobState, progress float32, publish bool,
) error {
	return pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		job, err := lockLeased(ctx, tx, l)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(
			ctx,
			`update transcode.jobs set progress = $2, updated_at = now()
			where id = $1`,
			l.JobID.String(),
			progress,
		); err != nil {
			return fmt.Errorf("record progress: %w", err)
		}
		if !publish {
			return nil
		}

		return s.ob.Enqueue(
			ctx,
			tx,
			contract.SubjectJobProgressed,
			&contract.TranscodeJobProgressed{
				JobId:      job.ID.String(),
				VideoId:    job.VideoID.String(),
				State:      ContractState(state),
				Progress:   progress,
				OccurredAt: timestamppb.Now(),
			},
		)
	})
}

// StartTask implements models.Worker.
func (s *Store) StartTask(ctx context.Context, l models.Lease, taskID uuid.UUID) error {
	return pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := lockLeased(ctx, tx, l); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, `update transcode.tasks set state = 'running',
			attempts = attempts + 1, progress = 0, failure_reason = null, started_at = now()
			where id = $1 and job_id = $2`, taskID.String(), l.JobID.String())

		return err
	})
}

// CompleteTask implements models.Worker. The rendition's objects are already
// in the store: an object is written before the row that references it.
func (s *Store) CompleteTask(
	ctx context.Context,
	l models.Lease,
	taskID uuid.UUID,
	r models.Rendition,
) error {
	return pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := lockLeased(ctx, tx, l); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `insert into transcode.renditions
			(id, job_id, profile, width, height, bitrate_bps, video_codec, audio_codec, codecs,
			 object_key, duration_seconds, size_bytes)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			on conflict (job_id, profile) do update set width = excluded.width,
				height = excluded.height, bitrate_bps = excluded.bitrate_bps,
				video_codec = excluded.video_codec, audio_codec = excluded.audio_codec,
				codecs = excluded.codecs, object_key = excluded.object_key,
				duration_seconds = excluded.duration_seconds, size_bytes = excluded.size_bytes`,
			uuid.NewV7().String(), l.JobID.String(), r.Profile, r.Width, r.Height, r.BitrateBps,
			r.VideoCodec, r.AudioCodec, r.Codecs, r.ObjectKey, r.DurationSeconds, r.SizeBytes,
		); err != nil {
			return fmt.Errorf("record rendition: %w", err)
		}

		_, err := tx.ExecContext(ctx, `update transcode.tasks set state = 'completed',
			progress = 1, completed_at = now() where id = $1`, taskID.String())

		return err
	})
}

// FailTask implements models.Worker.
func (s *Store) FailTask(
	ctx context.Context,
	l models.Lease,
	taskID uuid.UUID,
	reason string,
) error {
	return leaseLost(s.db.ExecContext(ctx, `update transcode.tasks t set state = 'failed',
		failure_reason = $5 from transcode.jobs j
		where t.id = $4 and t.job_id = j.id and j.id = $1 and j.worker_id = $2 and j.attempts = $3`,
		l.JobID.String(), l.WorkerID, l.Attempt, taskID.String(), reason))
}

// Complete implements models.Worker.
func (s *Store) Complete(ctx context.Context, l models.Lease, hlsKey, dashKey string) error {
	return pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		job, err := lockLeased(ctx, tx, l)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `update transcode.jobs set state = 'completed',
			progress = 1, hls_manifest_key = $2, dash_manifest_key = $3, worker_id = null,
			lease_expires_at = null, failure_reason = null, completed_at = now(), updated_at = now()
			where id = $1`, l.JobID.String(), hlsKey, dashKey); err != nil {
			return fmt.Errorf("complete job: %w", err)
		}

		var duration int32
		if job.Probe != nil {
			duration = int32(job.Probe.DurationSeconds + 0.5)
		}

		return s.ob.Enqueue(ctx, tx, contract.SubjectJobCompleted, &contract.TranscodeJobCompleted{
			JobId:           job.ID.String(),
			VideoId:         job.VideoID.String(),
			DurationSeconds: duration,
			OccurredAt:      timestamppb.Now(),
		})
	})
}

// Fail implements models.Worker.
func (s *Store) Fail(
	ctx context.Context, l models.Lease, reason string, permanent bool, backoff time.Duration,
) (models.Outcome, error) {
	var out models.Outcome

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		job, err := lockLeased(ctx, tx, l)
		if err != nil {
			return err
		}
		out.Attempts = job.Attempts

		if permanent || job.Attempts >= job.MaxAttempts {
			return s.failJob(ctx, tx, job.ID, job.VideoID, reason, job.Attempts)
		}

		out.Requeued = true
		_, err = tx.ExecContext(ctx, `update transcode.jobs set state = 'queued',
			failure_reason = $2, worker_id = null, lease_expires_at = null, queued_at = now(),
			not_before = now() + make_interval(secs => $3), updated_at = now() where id = $1`,
			job.ID.String(), reason, backoff.Seconds()*float64(job.Attempts))

		return err
	})

	return out, err
}

// DeleteVideo implements models.Purger. Rows go before objects: the purge
// sweep removes the objects later.
func (s *Store) DeleteVideo(ctx context.Context, tx *sql.Tx, videoID uuid.UUID) error {
	return s.inTx(ctx, tx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `delete from transcode.jobs where video_id = $1`,
			videoID.String()); err != nil {
			return fmt.Errorf("delete jobs: %w", err)
		}

		_, err := tx.ExecContext(ctx, `insert into transcode.deleted_videos (video_id)
			values ($1) on conflict do nothing`, videoID.String())

		return err
	})
}

// PendingPurges implements models.Purger.
func (s *Store) PendingPurges(
	ctx context.Context,
	olderThan time.Duration,
	limit int,
) ([]uuid.UUID, error) {
	rows, err := s.db.QueryContext(ctx, `select video_id from transcode.deleted_videos
		where purged_at is null and deleted_at < now() - make_interval(secs => $1)
		order by deleted_at limit $2`, olderThan.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("list pending purges: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(pg.UUID(&id)); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}

	return ids, rows.Err()
}

// MarkPurged implements models.Purger.
func (s *Store) MarkPurged(ctx context.Context, videoID uuid.UUID) error {
	_, err := s.db.ExecContext(ctx, `update transcode.deleted_videos set purged_at = now()
		where video_id = $1`, videoID.String())

	return err
}

// ContractState maps a job state onto the published enum.
func ContractState(s models.JobState) contract.JobState {
	switch s {
	case models.JobQueued:
		return contract.JobState_JOB_STATE_QUEUED
	case models.JobLeased:
		return contract.JobState_JOB_STATE_LEASED
	case models.JobProbing:
		return contract.JobState_JOB_STATE_PROBING
	case models.JobEncoding:
		return contract.JobState_JOB_STATE_ENCODING
	case models.JobPackaging:
		return contract.JobState_JOB_STATE_PACKAGING
	case models.JobCompleted:
		return contract.JobState_JOB_STATE_COMPLETED
	case models.JobFailed:
		return contract.JobState_JOB_STATE_FAILED
	default:
		return contract.JobState_JOB_STATE_UNSPECIFIED
	}
}

// Release implements models.Worker.
func (s *Store) Release(ctx context.Context, l models.Lease) error {
	return leaseLost(s.db.ExecContext(ctx, `update transcode.jobs set state = 'queued',
		attempts = attempts - 1, worker_id = null, lease_expires_at = null, queued_at = now(),
		updated_at = now() where `+guard, l.JobID.String(), l.WorkerID, l.Attempt))
}
