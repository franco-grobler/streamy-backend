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

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// videoColumns selects a video and its selected thumbnail. Queries alias
// video.videos as v.
const videoColumns = `v.id, v.channel_id, v.owner_id, v.title, v.description, v.category_id,
	v.tags, v.status, v.visibility, v.age_restricted, v.duration_seconds,
	coalesce(v.failure_reason, ''),
	coalesce(v.transcode_state, ''), v.transcode_progress, v.transcode_event_at,
	v.publish_requested, v.scheduled_at, v.published_at, coalesce(v.source_key, ''),
	v.original_filename, v.content_type,
	coalesce((select t.object_key from video.thumbnails t
		where t.video_id = v.id and t.selected), ''),
	v.created_at, v.updated_at`

type scanner interface {
	Scan(dest ...any) error
}

func scanVideo(row scanner) (*models.Video, error) {
	var (
		v                               models.Video
		tags                            pq.StringArray
		status, visibility              string
		eventAt, scheduled, publishedAt sql.NullTime
	)

	if err := row.Scan(
		pg.UUID(&v.ID), pg.UUID(&v.ChannelID), pg.UUID(&v.OwnerID), &v.Title, &v.Description,
		pg.NullUUID(&v.CategoryID), &tags, &status, &visibility, &v.AgeRestricted, &v.Duration,
		&v.FailureReason,
		&v.TranscodeState, &v.TranscodeProgress, &eventAt, &v.PublishRequested, &scheduled,
		&publishedAt, &v.SourceKey, &v.Filename, &v.ContentType, &v.ThumbnailKey,
		&v.CreatedAt, &v.UpdatedAt,
	); err != nil {
		return nil, err
	}

	v.Tags = []string(tags)
	if v.Tags == nil {
		v.Tags = []string{}
	}
	v.Status = models.Status(status)
	v.Visibility = models.Visibility(visibility)
	v.TranscodeEventAt = timePtr(eventAt)
	v.ScheduledAt = timePtr(scheduled)
	v.PublishedAt = timePtr(publishedAt)
	v.CreatedAt = v.CreatedAt.UTC()
	v.UpdatedAt = v.UpdatedAt.UTC()

	return &v, nil
}

func timePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	u := t.Time.UTC()

	return &u
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}

	return *t
}

// getVideo reads one video, locking its row when lock is set.
func getVideo(ctx context.Context, q pg.Querier, id uuid.UUID, lock bool) (*models.Video, error) {
	query := `select ` + videoColumns + ` from video.videos v where v.id = $1`
	if lock {
		query += ` for update of v`
	}

	v, err := scanVideo(q.QueryRowContext(ctx, query, id.String()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("video: read video: %w", err)
	}

	return v, nil
}

func queryVideos(
	ctx context.Context,
	q pg.Querier,
	query string,
	args ...any,
) ([]*models.Video, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("video: query videos: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*models.Video
	for rows.Next() {
		v, err := scanVideo(rows)
		if err != nil {
			return nil, fmt.Errorf("video: scan video: %w", err)
		}
		out = append(out, v)
	}

	return out, rows.Err()
}

func insertVideo(ctx context.Context, tx *sql.Tx, v *models.Video) error {
	_, err := tx.ExecContext(ctx, `insert into video.videos (id, channel_id, owner_id, title,
		description, category_id, tags, status, visibility, age_restricted, original_filename,
		content_type, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13)`,
		v.ID.String(), v.ChannelID.String(), v.OwnerID.String(), v.Title, v.Description,
		pg.Nullable(v.CategoryID), pq.StringArray(v.Tags), string(v.Status), string(v.Visibility),
		v.AgeRestricted, v.Filename, v.ContentType, v.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("video: insert video: %w", err)
	}

	return nil
}

func categoryExists(ctx context.Context, q pg.Querier, id uuid.UUID) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx,
		`select exists (select 1 from video.categories where id = $1)`, id.String()).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("video: read category: %w", err)
	}

	return ok, nil
}

const uploadColumns = `id, video_id, owner_id, multipart_id, object_key, status, size_bytes,
	part_size_bytes, part_count, content_type, parts, expires_at, completed_at, created_at,
	updated_at`

func scanUpload(row scanner) (*models.Upload, error) {
	var (
		u         models.Upload
		status    string
		parts     []byte
		completed sql.NullTime
	)

	if err := row.Scan(pg.UUID(&u.ID), pg.UUID(&u.VideoID), pg.UUID(&u.OwnerID), &u.MultipartID,
		&u.ObjectKey, &status, &u.SizeBytes, &u.PartSize, &u.PartCount, &u.ContentType, &parts,
		&u.ExpiresAt, &completed, &u.CreatedAt, &u.UpdatedAt,
	); err != nil {
		return nil, err
	}

	if err := json.Unmarshal(parts, &u.Parts); err != nil {
		return nil, fmt.Errorf("video: decode part manifest: %w", err)
	}
	u.Status = models.UploadStatus(status)
	u.CompletedAt = timePtr(completed)
	u.ExpiresAt = u.ExpiresAt.UTC()
	u.CreatedAt = u.CreatedAt.UTC()
	u.UpdatedAt = u.UpdatedAt.UTC()

	return &u, nil
}

func getUpload(ctx context.Context, q pg.Querier, id uuid.UUID, lock bool) (*models.Upload, error) {
	query := `select ` + uploadColumns + ` from video.uploads where id = $1`
	if lock {
		query += ` for update`
	}

	u, err := scanUpload(q.QueryRowContext(ctx, query, id.String()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("video: read upload: %w", err)
	}

	return u, nil
}

func insertUpload(ctx context.Context, tx *sql.Tx, u *models.Upload) error {
	_, err := tx.ExecContext(ctx, `insert into video.uploads (id, video_id, owner_id,
		multipart_id, object_key, status, size_bytes, part_size_bytes, part_count, content_type,
		expires_at, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)`,
		u.ID.String(), u.VideoID.String(), u.OwnerID.String(), u.MultipartID, u.ObjectKey,
		string(u.Status), u.SizeBytes, u.PartSize, u.PartCount, u.ContentType, u.ExpiresAt,
		u.CreatedAt,
	)
	if err != nil {
		if pg.IsUniqueViolation(err, "uploads_open_idx") {
			return models.Conflict("the video already has an open upload session")
		}

		return fmt.Errorf("video: insert upload: %w", err)
	}

	return nil
}

// queueDeletion records an object to remove, or a multipart upload to
// abort, once the transaction that stopped referencing it commits.
func queueDeletion(ctx context.Context, tx *sql.Tx, key, multipartID string) (uuid.UUID, error) {
	id := uuid.NewV7()

	var mid any
	if multipartID != "" {
		mid = multipartID
	}

	if _, err := tx.ExecContext(ctx,
		`insert into video.object_deletions (id, object_key, multipart_id) values ($1, $2, $3)`,
		id.String(), key, mid,
	); err != nil {
		return uuid.UUID{}, fmt.Errorf("video: queue object deletion: %w", err)
	}

	return id, nil
}
