package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/video"
	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// partLayout sizes the parts of a file: the configured part size, grown so
// that no file needs more parts than the store allows.
func partLayout(size, target int64) (partSize int64, count int) {
	partSize = max(target, (size+video.MaxParts-1)/video.MaxParts)
	count = int((size + partSize - 1) / partSize)

	return partSize, count
}

// openUpload creates the multipart upload for v's source, then, in one
// transaction, runs before (which inserts the video when it is new), moves
// the video to uploading and records the session. The multipart upload is
// created first so that the row never references something that does not
// exist; if the transaction fails it is aborted.
func (s *Service) openUpload(
	ctx context.Context,
	v *models.Video,
	size int64,
	contentType string,
	presign int,
	before func(tx *sql.Tx) error,
) (*models.Upload, error) {
	now := s.clock()
	partSize, count := partLayout(size, s.config.Upload.PartSize)
	up := &models.Upload{
		ID:          uuid.NewV7(),
		VideoID:     v.ID,
		OwnerID:     v.OwnerID,
		ObjectKey:   blob.Keys.Source(v.ID.String()),
		Status:      models.UploadOpen,
		SizeBytes:   size,
		PartSize:    partSize,
		PartCount:   count,
		ContentType: contentType,
		Parts:       []models.Part{},
		ExpiresAt:   now.Add(s.config.Upload.SessionTTL),
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	mid, err := s.blob.CreateMultipart(ctx, up.ObjectKey, blob.PutOptions{
		ContentType: contentType,
		Size:        size,
		Metadata:    map[string]string{"video-id": v.ID.String()},
	})
	if err != nil {
		return nil, fmt.Errorf("video: create multipart upload: %w", err)
	}
	up.MultipartID = string(mid)

	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if err := before(tx); err != nil {
			return err
		}
		if err := s.transition(ctx, tx, v, models.StatusUploading); err != nil {
			return err
		}

		return insertUpload(ctx, tx, up)
	})
	if err != nil {
		if abortErr := s.blob.AbortMultipart(ctx, up.ObjectKey, mid); abortErr != nil {
			s.logger.WarnContext(ctx, "could not abort an unrecorded multipart upload",
				"key", up.ObjectKey, "error", abortErr)
		}

		return nil, err
	}

	if presign <= 0 {
		presign = count
	}
	numbers := make([]int, 0, min(presign, count, s.config.Upload.PresignBatch))
	for n := 1; n <= count && len(numbers) < cap(numbers); n++ {
		numbers = append(numbers, n)
	}
	if up.Presigned, err = s.presign(ctx, up, numbers); err != nil {
		return nil, err
	}

	return up, nil
}

// presign issues part URLs valid until the session expires.
func (s *Service) presign(
	ctx context.Context,
	up *models.Upload,
	numbers []int,
) ([]models.PresignedPart, error) {
	ttl := up.ExpiresAt.Sub(s.clock())
	out := make([]models.PresignedPart, 0, len(numbers))
	for _, n := range numbers {
		url, err := s.blob.PresignPart(ctx, up.ObjectKey, blob.UploadID(up.MultipartID), n, ttl)
		if err != nil {
			return nil, fmt.Errorf("video: presign part %d: %w", n, err)
		}
		out = append(out, models.PresignedPart{Number: n, URL: url, ExpiresAt: up.ExpiresAt})
	}

	return out, nil
}

// CreateUpload opens a session against an existing draft.
func (s *Service) CreateUpload(
	ctx context.Context,
	owner uuid.UUID,
	in models.NewUpload,
) (*models.Upload, error) {
	v, err := getVideo(ctx, s.db, in.VideoID, false)
	if err != nil {
		return nil, err
	}
	if !v.OwnedBy(owner) {
		return nil, models.ErrForbidden
	}
	if v.Status != models.StatusDraft {
		return nil, models.Conflict(
			"an upload can only be opened against a draft; the video is %s",
			v.Status,
		)
	}

	return s.openUpload(ctx, v, in.SizeBytes, in.ContentType, in.PartCount, func(tx *sql.Tx) error {
		// Lock and re-read, so two concurrent sessions cannot both pass the
		// draft check above.
		locked, err := getVideo(ctx, tx, in.VideoID, true)
		if err != nil {
			return err
		}
		v.Status = locked.Status

		return nil
	})
}

// effective reports a session that has outlived its expiry as expired,
// before the sweep has got to it.
func (s *Service) effective(up *models.Upload) *models.Upload {
	if up.Status == models.UploadOpen && !s.clock().Before(up.ExpiresAt) {
		up.Status = models.UploadExpired
	}

	return up
}

// FindUpload returns a session's record.
func (s *Service) FindUpload(ctx context.Context, id uuid.UUID) (*models.Upload, error) {
	up, err := getUpload(ctx, s.db, id, false)
	if err != nil {
		return nil, err
	}

	return s.effective(up), nil
}

// GetUpload returns a session with the parts that have landed and, while it
// is open, fresh URLs for those that have not.
func (s *Service) GetUpload(ctx context.Context, id uuid.UUID) (*models.Upload, error) {
	up, err := s.FindUpload(ctx, id)
	if err != nil {
		return nil, err
	}

	if up.Status != models.UploadOpen {
		up.Received = up.Parts
		return up, nil
	}

	landed, err := s.blob.ListParts(ctx, up.ObjectKey, blob.UploadID(up.MultipartID))
	if err != nil {
		return nil, fmt.Errorf("video: list parts: %w", err)
	}

	have := map[int]bool{}
	up.Received = make([]models.Part, 0, len(landed))
	for _, p := range landed {
		have[p.Number] = true
		up.Received = append(up.Received, models.Part{Number: p.Number, ETag: p.ETag, Size: p.Size})
	}
	slices.SortFunc(up.Received, func(a, b models.Part) int { return a.Number - b.Number })

	var missing []int
	for n := 1; n <= up.PartCount && len(missing) < s.config.Upload.PresignBatch; n++ {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	if up.Presigned, err = s.presign(ctx, up, missing); err != nil {
		return nil, err
	}

	return up, nil
}

// PresignParts issues fresh URLs for the named parts of an open session.
func (s *Service) PresignParts(
	ctx context.Context,
	id uuid.UUID,
	parts []int,
) ([]models.PresignedPart, error) {
	up, err := s.FindUpload(ctx, id)
	if err != nil {
		return nil, err
	}
	if up.Status != models.UploadOpen {
		return nil, models.Conflict("the upload session is %s", up.Status)
	}

	numbers := slices.Clone(parts)
	slices.Sort(numbers)
	numbers = slices.Compact(numbers)
	for _, n := range numbers {
		if n < 1 || n > up.PartCount {
			return nil, models.Invalid("partNumbers", "part %d is outside 1..%d", n, up.PartCount)
		}
	}

	return s.presign(ctx, up, numbers)
}

// checkManifest validates the parts a client reports against what the
// session expects: every part from 1 to the part count, once each.
func checkManifest(up *models.Upload, parts []models.Part) ([]models.Part, error) {
	ordered := slices.Clone(parts)
	slices.SortFunc(ordered, func(a, b models.Part) int { return a.Number - b.Number })

	for i, p := range ordered {
		if p.Number < 1 || p.Number > up.PartCount {
			return nil, models.Invalid("parts", "part %d is outside 1..%d", p.Number, up.PartCount)
		}
		if i > 0 && ordered[i-1].Number == p.Number {
			return nil, models.Invalid("parts", "part %d is listed twice", p.Number)
		}
		ordered[i].ETag = strings.Trim(p.ETag, `"`)
	}
	if len(ordered) != up.PartCount {
		return nil, models.Invalid("parts", "the upload has %d parts and %d were reported",
			up.PartCount, len(ordered))
	}

	return ordered, nil
}

// CompleteUpload finalises the source object and, in one transaction, moves
// the video to uploaded, closes the session, and publishes
// video.upload.completed.
func (s *Service) CompleteUpload(
	ctx context.Context,
	id uuid.UUID,
	parts []models.Part,
) (*models.Video, *models.Upload, error) {
	up, err := s.FindUpload(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if up.Status != models.UploadOpen {
		return nil, nil, models.Conflict("the upload session is %s", up.Status)
	}

	ordered, err := checkManifest(up, parts)
	if err != nil {
		return nil, nil, err
	}

	size, err := s.finishMultipart(ctx, up, ordered)
	if err != nil {
		return nil, nil, err
	}

	var v *models.Video
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		locked, err := getUpload(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if locked.Status != models.UploadOpen {
			return models.Conflict("the upload session is %s", locked.Status)
		}

		if v, err = getVideo(ctx, tx, up.VideoID, true); err != nil {
			return err
		}
		if err := s.transition(ctx, tx, v, models.StatusUploaded); err != nil {
			return err
		}

		v.SourceKey = up.ObjectKey
		if _, err := tx.ExecContext(ctx, `update video.videos set source_key = $2 where id = $1`,
			v.ID.String(), v.SourceKey); err != nil {
			return fmt.Errorf("video: record source: %w", err)
		}

		manifest, err := json.Marshal(ordered)
		if err != nil {
			return fmt.Errorf("video: encode part manifest: %w", err)
		}
		now := s.clock()
		if _, err := tx.ExecContext(ctx, `update video.uploads set status = 'completed', parts = $2,
			completed_at = $3, updated_at = $3 where id = $1`,
			up.ID.String(), pg.JSON(manifest), now); err != nil {
			return fmt.Errorf("video: complete session: %w", err)
		}
		up.Status = models.UploadCompleted
		up.Parts = ordered
		up.Received = ordered
		up.CompletedAt = &now
		up.UpdatedAt = now

		return s.outbox.Enqueue(ctx, tx, videocontract.SubjectUploadCompleted,
			&videocontract.VideoUploadCompleted{
				VideoId:         v.ID.String(),
				ChannelId:       v.ChannelID.String(),
				SourceObjectKey: up.ObjectKey,
				OccurredAt:      timestamppb.New(now),
			})
	})
	if err != nil {
		return nil, nil, err
	}

	s.metrics.uploadDuration.Record(ctx, up.CompletedAt.Sub(up.CreatedAt).Seconds())
	s.metrics.uploadBytes.Record(ctx, size)
	s.metrics.uploadParts.Record(ctx, int64(len(ordered)))

	return v, up, nil
}

// finishMultipart completes the multipart upload after checking every
// reported part has landed with the ETag the client was given. A retry
// after a crash between completing the object and committing the row finds
// the upload already gone and the object in place, and carries on.
func (s *Service) finishMultipart(
	ctx context.Context,
	up *models.Upload,
	ordered []models.Part,
) (int64, error) {
	mid := blob.UploadID(up.MultipartID)

	landed, err := s.blob.ListParts(ctx, up.ObjectKey, mid)
	if err != nil {
		if obj, statErr := s.blob.Stat(ctx, up.ObjectKey); statErr == nil {
			return obj.Size, nil
		}

		return 0, fmt.Errorf("video: list parts: %w", err)
	}

	etags := map[int]string{}
	for _, p := range landed {
		etags[p.Number] = strings.Trim(p.ETag, `"`)
	}

	blobParts := make([]blob.Part, 0, len(ordered))
	for _, p := range ordered {
		etag, ok := etags[p.Number]
		if !ok {
			return 0, models.Invalid("parts", "part %d has not been uploaded", p.Number)
		}
		if etag != p.ETag {
			return 0, models.Invalid("parts", "part %d does not match the uploaded data", p.Number)
		}
		blobParts = append(blobParts, blob.Part{Number: p.Number, ETag: p.ETag})
	}

	obj, err := s.blob.CompleteMultipart(ctx, up.ObjectKey, mid, blobParts)
	if err != nil {
		return 0, fmt.Errorf("video: complete multipart upload: %w", err)
	}

	return obj.Size, nil
}

// AbortUpload abandons an open session: the video returns to draft, and the
// multipart upload is aborted once the row says so.
func (s *Service) AbortUpload(ctx context.Context, id uuid.UUID) error {
	var queued []uuid.UUID
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		up, err := getUpload(ctx, tx, id, true)
		if err != nil {
			return err
		}

		switch up.Status {
		case models.UploadAborted, models.UploadExpired:
			return nil
		case models.UploadCompleted:
			return models.Conflict("the upload has already completed")
		}

		q, err := s.closeSession(ctx, tx, up, models.UploadAborted)
		queued = append(queued, q)

		return err
	})
	if err != nil {
		return err
	}

	s.removeObjects(ctx, queued)

	return nil
}

// closeSession marks an open session aborted or expired, returns its video
// to draft, and queues the multipart abort.
func (s *Service) closeSession(
	ctx context.Context,
	tx *sql.Tx,
	up *models.Upload,
	to models.UploadStatus,
) (uuid.UUID, error) {
	if _, err := tx.ExecContext(ctx,
		`update video.uploads set status = $2, updated_at = $3 where id = $1`,
		up.ID.String(), string(to), s.clock()); err != nil {
		return uuid.UUID{}, fmt.Errorf("video: close session: %w", err)
	}

	v, err := getVideo(ctx, tx, up.VideoID, true)
	if err != nil {
		return uuid.UUID{}, err
	}
	if v.Status == models.StatusUploading {
		if err := s.transition(ctx, tx, v, models.StatusDraft); err != nil {
			return uuid.UUID{}, err
		}
	}

	return queueDeletion(ctx, tx, up.ObjectKey, up.MultipartID)
}

// timestampNow is the service clock as a protobuf timestamp.
func timestampNow(s *Service) *timestamppb.Timestamp {
	return timestamppb.New(s.clock())
}
