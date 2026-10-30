package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/lib/pq"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Reindex implements models.SearchService. The rebuild itself runs on the
// module's worker, so the request returns as soon as it is queued.
func (s *Service) Reindex(
	ctx context.Context,
	only *models.EntityType,
	since *time.Time,
) (*models.ReindexJob, error) {
	job := &models.ReindexJob{
		ID:        uuid.NewV7(),
		State:     models.JobQueued,
		Type:      only,
		Since:     since,
		CreatedAt: s.clock(),
	}

	var typ any
	if only != nil {
		typ = string(*only)
	}
	var from any
	if since != nil {
		from = *since
	}

	if _, err := s.db.ExecContext(ctx, `insert into search.reindex_jobs (id, state, type, since,
		created_at) values ($1, 'queued', $2, $3, $4)`, job.ID.String(), typ, from, job.CreatedAt,
	); err != nil {
		if pg.IsUniqueViolation(err, "reindex_jobs_active_idx") {
			return nil, models.ErrReindexRunning
		}
		return nil, fmt.Errorf("search: queue rebuild: %w", err)
	}

	select {
	case s.wake <- struct{}{}:
	default:
	}

	return job, nil
}

// RunReindexer runs queued rebuilds until ctx ends, waking when one is queued
// here and polling for those queued by another replica.
func (s *Service) RunReindexer(ctx context.Context) {
	ticker := time.NewTicker(s.config.Reindex.Poll)
	defer ticker.Stop()

	for {
		if _, err := s.ReindexOnce(ctx); err != nil && ctx.Err() == nil {
			s.logger.ErrorContext(ctx, "rebuild worker failed", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

// ReindexOnce fails rebuilds that have stopped making progress, then claims
// and runs the oldest queued one. It reports whether it ran one.
func (s *Service) ReindexOnce(ctx context.Context) (bool, error) {
	now := s.clock()
	if _, err := s.db.ExecContext(ctx, `update search.reindex_jobs set state = 'failed',
		failure_reason = 'interrupted: no progress before the stale deadline', completed_at = $1
		where state = 'running' and heartbeat_at < $2`,
		now, now.Add(-s.config.Reindex.StaleAfter)); err != nil {
		return false, fmt.Errorf("search: expire rebuilds: %w", err)
	}

	var (
		job   models.ReindexJob
		typ   sql.NullString
		since sql.NullTime
	)
	err := s.db.QueryRowContext(ctx, `update search.reindex_jobs set state = 'running',
		started_at = $1, heartbeat_at = $1
		where id = (
			select id from search.reindex_jobs where state = 'queued'
			order by id limit 1 for update skip locked
		)
		returning id, type, since`, now).Scan(pg.UUID(&job.ID), &typ, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("search: claim rebuild: %w", err)
	}
	if typ.Valid {
		t := models.EntityType(typ.String)
		job.Type = &t
	}
	if since.Valid {
		job.Since = &since.Time
	}

	start := time.Now()
	n, runErr := s.rebuild(ctx, &job)
	s.metrics.reindexDuration.Record(ctx, time.Since(start).Seconds())

	state, reason := models.JobCompleted, ""
	if runErr != nil {
		state, reason = models.JobFailed, runErr.Error()
		s.logger.ErrorContext(ctx, "rebuild failed", "job_id", job.ID.String(), "error", runErr)
	}

	// The outcome is recorded even when ctx has ended, so a shutdown does not
	// leave the job claimed until the stale deadline.
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `update search.reindex_jobs
		set state = $2, documents_indexed = $3, completed_at = $4, failure_reason = nullif($5, '')
		where id = $1`, job.ID.String(), string(state), n, s.clock(), reason); err != nil {
		return true, fmt.Errorf("search: finish rebuild: %w", err)
	}

	return true, runErr
}

// rebuild builds a new documents table from the owning modules' ports and
// swaps it in, so search keeps answering from the old one throughout.
//
// It walks every entity the index has heard of, not the bus: retention there
// is finite and the modules are authoritative. The contracts offer no way to
// enumerate a module's entities, so an entity no event ever named cannot be
// found this way. Events applied while the rebuild runs are not lost: their
// entities are taken from the live table at the swap.
func (s *Service) rebuild(ctx context.Context, job *models.ReindexJob) (int64, error) {
	started := s.clock()

	if _, err := s.db.ExecContext(ctx, `drop table if exists `+rebuildTable+`;
		create table `+rebuildTable+` (like `+liveTable+`
			including defaults including generated including constraints)`); err != nil {
		return 0, fmt.Errorf("search: create rebuild table: %w", err)
	}

	types := models.Types
	if job.Type != nil {
		types = []models.EntityType{*job.Type}
	}

	var indexed int64
	for _, typ := range types {
		n, err := s.rebuildType(ctx, job, typ)
		if err != nil {
			return 0, err
		}
		indexed += n
	}

	// Types outside the rebuild are carried over as they are.
	scope := make([]string, len(types))
	for i, t := range types {
		scope[i] = string(t)
	}
	if _, err := s.db.ExecContext(ctx, `insert into `+rebuildTable+` (`+documentColumns+`)
		select `+documentColumns+` from `+liveTable+` where type <> all($1::text[])`,
		pq.StringArray(scope)); err != nil {
		return 0, fmt.Errorf("search: carry over documents: %w", err)
	}

	renames, err := s.indexRebuild(ctx)
	if err != nil {
		return 0, err
	}

	if err := s.swap(ctx, started, renames); err != nil {
		return 0, err
	}

	return indexed, nil
}

// rebuildType walks one type's entities in rate-limited batches.
func (s *Service) rebuildType(
	ctx context.Context,
	job *models.ReindexJob,
	typ models.EntityType,
) (int64, error) {
	var (
		after   any
		indexed int64
	)

	for {
		ids, err := s.candidates(ctx, typ, after)
		if err != nil || len(ids) == 0 {
			return indexed, err
		}
		after = ids[len(ids)-1].String()

		docs, err := s.fetchDocuments(ctx, typ, ids)
		if err != nil {
			return 0, err
		}

		for _, id := range ids {
			d, ok := docs[id]
			if !ok {
				continue
			}

			unchanged := job.Since != nil && !d.SourceUpdatedAt.IsZero() &&
				d.SourceUpdatedAt.Before(*job.Since)
			if unchanged {
				res, err := s.db.ExecContext(ctx, `insert into `+rebuildTable+`
					(`+documentColumns+`) select `+documentColumns+` from `+liveTable+`
					where entity_id = $1`, id.String())
				if err != nil {
					return 0, fmt.Errorf("search: carry over document: %w", err)
				}
				if n, _ := res.RowsAffected(); n > 0 {
					continue
				}
			}

			if err := upsertDocument(ctx, s.db, rebuildTable, d); err != nil {
				return 0, err
			}
			indexed++
		}

		if _, err := s.db.ExecContext(ctx, `update search.reindex_jobs set heartbeat_at = $2,
			documents_indexed = documents_indexed + $3 where id = $1`,
			job.ID.String(), s.clock(), len(docs)); err != nil {
			return 0, fmt.Errorf("search: record rebuild progress: %w", err)
		}

		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(s.config.Reindex.Interval):
		}
	}
}

// candidates is the next batch of one type's entities the index has heard of
// and that have not been deleted.
func (s *Service) candidates(
	ctx context.Context,
	typ models.EntityType,
	after any,
) ([]uuid.UUID, error) {
	rows, err := s.db.QueryContext(ctx, `select entity_id from search.index_state
		where type = $1 and not deleted and ($2::uuid is null or entity_id > $2::uuid)
		order by entity_id limit $3`, string(typ), after, s.config.Reindex.Batch)
	if err != nil {
		return nil, fmt.Errorf("search: list rebuild candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(pg.UUID(&id)); err != nil {
			return nil, fmt.Errorf("search: scan rebuild candidate: %w", err)
		}
		ids = append(ids, id)
	}

	return ids, rows.Err()
}

// rename is an index built on the rebuild table under a temporary name, to
// take the live index's name once the live table is gone.
type rename struct{ temporary, final string }

// indexRebuild gives the rebuild table every index the live table has, read
// from the catalogue so that it cannot drift from schema.sql. Indexes are
// built after the bulk load, which is cheaper than maintaining them through
// it.
func (s *Service) indexRebuild(ctx context.Context) ([]rename, error) {
	rows, err := s.db.QueryContext(ctx, `select i.indexname, i.indexdef, coalesce(c.contype, '')
		from pg_indexes i
		left join pg_constraint c on c.conname = i.indexname
			and c.connamespace = 'search'::regnamespace
		where i.schemaname = 'search' and i.tablename = 'documents'
		order by i.indexname`)
	if err != nil {
		return nil, fmt.Errorf("search: read live indexes: %w", err)
	}

	type index struct{ name, def, constraint string }
	var indexes []index
	for rows.Next() {
		var ix index
		if err := rows.Scan(&ix.name, &ix.def, &ix.constraint); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("search: scan live index: %w", err)
		}
		indexes = append(indexes, ix)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search: read live indexes: %w", err)
	}

	renames := make([]rename, 0, len(indexes))
	for _, ix := range indexes {
		temporary := ix.name + "_rebuild"
		def := strings.Replace(ix.def,
			"INDEX "+ix.name+" ON search.documents ",
			"INDEX "+temporary+" ON search.documents_rebuild ", 1)
		if def == ix.def {
			return nil, fmt.Errorf("search: cannot rebuild index %s from %q", ix.name, ix.def)
		}

		if _, err := s.db.ExecContext(ctx, def); err != nil {
			return nil, fmt.Errorf("search: build index %s: %w", temporary, err)
		}

		var constraint string
		switch ix.constraint {
		case "p":
			constraint = "primary key"
		case "u":
			constraint = "unique"
		}
		if constraint != "" {
			if _, err := s.db.ExecContext(ctx, `alter table `+rebuildTable+` add constraint `+
				temporary+` `+constraint+` using index `+temporary); err != nil {
				return nil, fmt.Errorf("search: constrain %s: %w", temporary, err)
			}
		}

		renames = append(renames, rename{temporary: temporary, final: ix.name})
	}

	return renames, nil
}

// swap replaces the live table with the rebuilt one. Under an exclusive lock,
// so no event can land in between, every entity an event touched since the
// rebuild began is taken from the live table, which already reflects it —
// including removals, so a video hidden mid-rebuild stays hidden.
func (s *Service) swap(ctx context.Context, started time.Time, renames []rename) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		statements := []string{
			`lock table ` + liveTable + ` in access exclusive mode`,
			`delete from ` + rebuildTable + ` where entity_id in (
				select entity_id from search.index_state where applied_at >= $1)`,
			`insert into ` + rebuildTable + ` (` + documentColumns + `)
				select ` + documentColumns + ` from ` + liveTable + `
				where entity_id in (select entity_id from search.index_state where applied_at >= $1)`,
			`drop table ` + liveTable,
			`alter table ` + rebuildTable + ` rename to documents`,
		}
		for _, r := range renames {
			statements = append(statements,
				`alter index search.`+r.temporary+` rename to `+r.final)
		}

		for _, stmt := range statements {
			var args []any
			if strings.Contains(stmt, "$1") {
				args = []any{started}
			}
			if _, err := tx.ExecContext(ctx, stmt, args...); err != nil {
				return fmt.Errorf("search: swap in the rebuilt index: %w", err)
			}
		}

		return nil
	})
}
