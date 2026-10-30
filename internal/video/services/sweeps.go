package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// maxDeletionAttempts bounds how often a queued deletion is retried before
// it is given up on and left to the store's own lifecycle rules.
const maxDeletionAttempts = 10

// recordTransition counts a lifecycle move.
func (s *Service) recordTransition(ctx context.Context, from, to models.Status) {
	s.metrics.transitions.Add(ctx, 1, metric.WithAttributes(
		attribute.String("from", string(from)),
		attribute.String("to", string(to)),
	))
}

// removeObjects processes deletions queued by a request that has just
// committed. Whatever fails stays queued for the sweep.
func (s *Service) removeObjects(ctx context.Context, ids []uuid.UUID) {
	if len(ids) == 0 {
		return
	}

	if _, err := s.runDeletions(context.WithoutCancel(ctx), ids); err != nil {
		s.logger.WarnContext(ctx, "queued object deletions will be retried", "error", err)
	}
}

// SweepDeletions removes queued objects and aborts queued multipart
// uploads. It returns how many entries it settled.
func (s *Service) SweepDeletions(ctx context.Context) (int, error) {
	return s.runDeletions(ctx, nil)
}

// runDeletions settles up to a batch of queued deletions, only those in ids
// when ids is set. Entries are claimed with SKIP LOCKED, so instances
// sweeping at once share the work rather than repeat it.
func (s *Service) runDeletions(ctx context.Context, ids []uuid.UUID) (int, error) {
	settled := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var filter any
		if ids != nil {
			filter = pg.UUIDs(ids)
		}

		rows, err := tx.QueryContext(
			ctx,
			`select id, object_key, coalesce(multipart_id, ''), attempts
			from video.object_deletions where ($1::uuid[] is null or id = any($1::uuid[]))
			order by id limit $2 for update skip locked`,
			filter,
			s.config.Sweeps.Batch,
		)
		if err != nil {
			return fmt.Errorf("video: claim deletions: %w", err)
		}

		type entry struct {
			id               uuid.UUID
			key, multipartID string
			attempts         int
		}
		var entries []entry
		for rows.Next() {
			var e entry
			if err := rows.Scan(pg.UUID(&e.id), &e.key, &e.multipartID, &e.attempts); err != nil {
				_ = rows.Close()
				return fmt.Errorf("video: scan deletion: %w", err)
			}
			entries = append(entries, e)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("video: claim deletions: %w", err)
		}

		var done, failed []uuid.UUID
		for _, e := range entries {
			var err error
			if e.multipartID != "" {
				err = s.blob.AbortMultipart(ctx, e.key, blob.UploadID(e.multipartID))
			} else {
				err = s.blob.Delete(ctx, e.key)
			}

			switch {
			case err == nil || errors.Is(err, blob.ErrNotFound):
				done = append(done, e.id)
			case e.attempts+1 >= maxDeletionAttempts:
				s.logger.ErrorContext(ctx, "giving up on an object deletion", "key", e.key,
					"multipart_id", e.multipartID, "error", err)
				done = append(done, e.id)
			default:
				s.logger.WarnContext(ctx, "object deletion failed", "key", e.key, "error", err)
				failed = append(failed, e.id)
			}
		}

		if len(done) > 0 {
			if _, err := tx.ExecContext(
				ctx,
				`delete from video.object_deletions where id = any($1::uuid[])`,
				pg.UUIDs(done),
			); err != nil {
				return fmt.Errorf("video: settle deletions: %w", err)
			}
		}
		if len(failed) > 0 {
			if _, err := tx.ExecContext(
				ctx,
				`update video.object_deletions set attempts = attempts + 1
				where id = any($1::uuid[])`,
				pg.UUIDs(failed),
			); err != nil {
				return fmt.Errorf("video: count deletion attempts: %w", err)
			}
		}
		settled = len(done)

		return nil
	})

	return settled, err
}

// SweepScheduled publishes ready videos whose publication was requested and
// whose scheduled time has passed. Every instance runs it; FOR UPDATE SKIP
// LOCKED makes sure exactly one publishes each video. It returns how many it
// published.
func (s *Service) SweepScheduled(ctx context.Context) (int, error) {
	published := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		videos, err := queryVideos(ctx, tx, `select `+videoColumns+` from video.videos v
			where v.status = 'ready' and v.publish_requested
			  and (v.scheduled_at is null or v.scheduled_at <= $1)
			order by v.scheduled_at nulls first, v.id
			limit $2 for update of v skip locked`, s.clock(), s.config.Sweeps.Batch)
		if err != nil {
			return err
		}

		for _, v := range videos {
			if err := s.publish(ctx, tx, v); err != nil {
				return err
			}
		}
		published = len(videos)

		return nil
	})

	return published, err
}

// SweepAbandoned expires open upload sessions past their expiry, returns
// their videos to draft, and aborts their multipart uploads. It returns how
// many sessions it expired.
func (s *Service) SweepAbandoned(ctx context.Context) (int, error) {
	var queued []uuid.UUID
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `select `+uploadColumns+` from video.uploads
			where status = 'open' and expires_at <= $1
			order by expires_at limit $2 for update skip locked`, s.clock(), s.config.Sweeps.Batch)
		if err != nil {
			return fmt.Errorf("video: claim abandoned uploads: %w", err)
		}

		var uploads []*models.Upload
		for rows.Next() {
			up, err := scanUpload(rows)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("video: scan upload: %w", err)
			}
			uploads = append(uploads, up)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("video: claim abandoned uploads: %w", err)
		}

		for _, up := range uploads {
			id, err := s.closeSession(ctx, tx, up, models.UploadExpired)
			if err != nil {
				return err
			}
			queued = append(queued, id)
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	if len(queued) > 0 {
		s.metrics.abandoned.Add(ctx, int64(len(queued)))
	}
	s.removeObjects(ctx, queued)

	return len(queued), nil
}
