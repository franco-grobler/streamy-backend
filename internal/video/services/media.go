package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"path"
	"regexp"
	"strings"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// UploadedThumbnailPrefix starts the file name of a creator-supplied
// thumbnail. Generated and uploaded thumbnails share one prefix in the
// store and are told apart by name (docs/design/storage.md).
const UploadedThumbnailPrefix = "custom-"

// The types and largest sizes of the files a creator uploads. Neither size
// can be signed into a pre-signed PUT, so each is checked twice: against the
// size declared when the URL is requested, and against the stored object
// when the upload is confirmed.
const (
	ThumbnailContentType       = "image/jpeg"
	MaxThumbnailBytes    int64 = 2 << 20
	CaptionContentType         = "text/vtt"
	MaxCaptionBytes      int64 = 1 << 20
)

var languageTag = regexp.MustCompile(`^[a-z0-9]{1,8}(-[a-z0-9]{1,8})*$`)

// NormaliseLanguage lower-cases a BCP 47 tag and checks it is safe to use in
// an object key. Tags compare case-insensitively, so "en-US" and "en-us"
// are one track.
func NormaliseLanguage(lang string) (string, error) {
	lang = strings.ToLower(lang)
	if !languageTag.MatchString(lang) {
		return "", models.Invalid("language", "%q is not a BCP 47 language tag", lang)
	}

	return lang, nil
}

func thumbnailPrefix(videoID uuid.UUID) string {
	return path.Dir(blob.Keys.Thumbnail(videoID.String(), "x")) + "/"
}

// checkObject requires an object to exist, reporting a missing one against
// the objectKey property.
func (s *Service) checkObject(ctx context.Context, key string) error {
	_, err := s.statObject(ctx, key)
	return err
}

func (s *Service) statObject(ctx context.Context, key string) (blob.Object, error) {
	obj, err := s.blob.Stat(ctx, key)
	if errors.Is(err, blob.ErrNotFound) {
		return blob.Object{}, models.Invalid("objectKey", "nothing has been uploaded to %s", key)
	}
	if err != nil {
		return blob.Object{}, fmt.Errorf("video: stat %s: %w", key, err)
	}

	return obj, nil
}

// checkUpload requires a creator's upload to exist, to be of contentType,
// and to be no larger than limit. One that is there but fails is deleted, so
// a rejected file does not linger where the video's media is kept.
func (s *Service) checkUpload(ctx context.Context, key, contentType string, limit int64) error {
	obj, err := s.statObject(ctx, key)
	if err != nil {
		return err
	}

	var reason error
	if mediaType, _, _ := mime.ParseMediaType(obj.ContentType); mediaType != contentType {
		reason = models.Invalid("objectKey", "%s is %q, not %s", key, obj.ContentType, contentType)
	} else if obj.Size > limit {
		reason = models.Invalid("objectKey", "%s is %d bytes, more than the %d allowed",
			key, obj.Size, limit)
	} else {
		return nil
	}

	if err := s.blob.Delete(ctx, key); err != nil {
		// An orphan costs storage and nothing else; the reaper finds it.
		s.logger.WarnContext(ctx, "could not delete a rejected upload", "key", key, "error", err)
	}

	return reason
}

// presignUpload issues a URL for one whole file at key, after checking what
// the creator declared about it against what the key accepts.
func (s *Service) presignUpload(
	ctx context.Context,
	videoID uuid.UUID,
	key, contentType string,
	limit int64,
	in models.MediaUpload,
) (*models.PresignedUpload, error) {
	if in.ContentType != contentType {
		return nil, models.Invalid("contentType", "must be %s", contentType)
	}
	if in.SizeBytes < 1 || in.SizeBytes > limit {
		return nil, models.Invalid("sizeBytes", "must be between 1 and %d bytes", limit)
	}
	// A deleted video's row is gone, so this is also what refuses uploads
	// to one.
	if _, err := getVideo(ctx, s.db, videoID, false); err != nil {
		return nil, err
	}

	ttl := s.config.Media.UploadTTL
	expires := s.clock().Add(ttl)

	url, err := s.blob.PresignPut(ctx, key, contentType, ttl)
	if err != nil {
		return nil, fmt.Errorf("video: presign %s: %w", key, err)
	}

	return &models.PresignedUpload{
		Key:       key,
		URL:       url,
		Method:    "PUT",
		Headers:   map[string]string{"Content-Type": contentType},
		ExpiresAt: expires,
	}, nil
}

// PresignThumbnailUpload issues a URL for a new custom thumbnail. Every call
// names a fresh key, so an upload never overwrites another candidate, and
// SetThumbnail selects it once it has landed.
func (s *Service) PresignThumbnailUpload(
	ctx context.Context,
	videoID uuid.UUID,
	in models.MediaUpload,
) (*models.PresignedUpload, error) {
	key := blob.Keys.Thumbnail(videoID.String(), UploadedThumbnailPrefix+uuid.NewV7().String())

	return s.presignUpload(ctx, videoID, key, ThumbnailContentType, MaxThumbnailBytes, in)
}

// PresignCaptionUpload issues a URL for a language's track, at the key
// derived for it. CreateCaption or ReplaceCaption records it once it has
// landed.
func (s *Service) PresignCaptionUpload(
	ctx context.Context,
	videoID uuid.UUID,
	lang string,
	in models.MediaUpload,
) (*models.PresignedUpload, error) {
	lang, err := NormaliseLanguage(lang)
	if err != nil {
		return nil, err
	}

	return s.presignUpload(ctx, videoID, blob.Keys.Caption(videoID.String(), lang),
		CaptionContentType, MaxCaptionBytes, in)
}

// lockVideo locks a video for a change to its media.
func lockVideo(ctx context.Context, tx *sql.Tx, id uuid.UUID) (*models.Video, error) {
	return getVideo(ctx, tx, id, true)
}

// captionKey checks that a client-reported key is the one derived for the
// track. Keys are derived from identifiers, never chosen by users.
func captionKey(videoID uuid.UUID, lang, objectKey string) error {
	if want := blob.Keys.Caption(videoID.String(), lang); objectKey != want {
		return models.Invalid("objectKey", "a %s track must be stored at %s", lang, want)
	}

	return nil
}

func scanCaptions(rows *sql.Rows) ([]*models.Caption, error) {
	defer func() { _ = rows.Close() }()

	var out []*models.Caption
	for rows.Next() {
		var c models.Caption
		if err := rows.Scan(pg.UUID(&c.VideoID), &c.Language, &c.Label, &c.Automatic,
			&c.ObjectKey, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("video: scan caption: %w", err)
		}
		out = append(out, &c)
	}

	return out, rows.Err()
}

const captionColumns = `video_id, language, label, automatic, object_key, created_at, updated_at`

// withURL signs a caption's URL.
func (s *Service) withURL(ctx context.Context, c *models.Caption) (*models.Caption, error) {
	url, err := s.blob.Presign(ctx, c.ObjectKey, blob.OpGet, s.config.Captions.URLTTL)
	if err != nil {
		return nil, fmt.Errorf("video: presign caption: %w", err)
	}
	c.URL = url

	return c, nil
}

// ListCaptions returns every track, each with a pre-signed URL.
func (s *Service) ListCaptions(ctx context.Context, videoID uuid.UUID) ([]*models.Caption, error) {
	rows, err := s.db.QueryContext(ctx, `select `+captionColumns+` from video.captions
		where video_id = $1 order by language`, videoID.String())
	if err != nil {
		return nil, fmt.Errorf("video: list captions: %w", err)
	}

	captions, err := scanCaptions(rows)
	if err != nil {
		return nil, err
	}

	for _, c := range captions {
		if _, err := s.withURL(ctx, c); err != nil {
			return nil, err
		}
	}

	return captions, nil
}

// CreateCaption adds a track whose file is already at its derived key.
func (s *Service) CreateCaption(
	ctx context.Context,
	videoID uuid.UUID,
	in models.Caption,
) (*models.Caption, error) {
	lang, err := NormaliseLanguage(in.Language)
	if err != nil {
		return nil, err
	}
	if err := captionKey(videoID, lang, in.ObjectKey); err != nil {
		return nil, err
	}
	if err := s.checkUpload(ctx, in.ObjectKey, CaptionContentType, MaxCaptionBytes); err != nil {
		return nil, err
	}

	var c *models.Caption
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		v, err := lockVideo(ctx, tx, videoID)
		if err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, `insert into video.captions
			(video_id, language, label, object_key, created_at, updated_at)
			values ($1, $2, $3, $4, $5, $5) returning `+captionColumns,
			videoID.String(), lang, in.Label, in.ObjectKey, s.clock())
		var created []*models.Caption
		if err == nil {
			created, err = scanCaptions(rows)
		}
		if pg.IsUniqueViolation(err) {
			return models.Conflict("the video already has a %s track", lang)
		}
		if err != nil {
			return fmt.Errorf("video: insert caption: %w", err)
		}
		c = created[0]

		return s.enqueueUpdated(ctx, tx, v, videocontract.VideoField_VIDEO_FIELD_CAPTIONS)
	})
	if err != nil {
		return nil, err
	}

	return s.withURL(ctx, c)
}

// ReplaceCaption replaces a track's file and label.
func (s *Service) ReplaceCaption(
	ctx context.Context,
	videoID uuid.UUID,
	in models.Caption,
) (*models.Caption, error) {
	lang, err := NormaliseLanguage(in.Language)
	if err != nil {
		return nil, err
	}
	if err := captionKey(videoID, lang, in.ObjectKey); err != nil {
		return nil, err
	}
	if err := s.checkUpload(ctx, in.ObjectKey, CaptionContentType, MaxCaptionBytes); err != nil {
		return nil, err
	}

	var c *models.Caption
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		v, err := lockVideo(ctx, tx, videoID)
		if err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, `update video.captions set label = $3, object_key = $4,
			automatic = false, updated_at = $5 where video_id = $1 and language = $2
			returning `+captionColumns,
			videoID.String(), lang, in.Label, in.ObjectKey, s.clock())
		if err != nil {
			return fmt.Errorf("video: replace caption: %w", err)
		}
		updated, err := scanCaptions(rows)
		if err != nil {
			return err
		}
		if len(updated) == 0 {
			return models.ErrNotFound
		}
		c = updated[0]

		return s.enqueueUpdated(ctx, tx, v, videocontract.VideoField_VIDEO_FIELD_CAPTIONS)
	})
	if err != nil {
		return nil, err
	}

	return s.withURL(ctx, c)
}

// DeleteCaption removes a track's row, then its file.
func (s *Service) DeleteCaption(ctx context.Context, videoID uuid.UUID, lang string) error {
	lang, err := NormaliseLanguage(lang)
	if err != nil {
		return models.ErrNotFound
	}

	var queued uuid.UUID
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		v, err := lockVideo(ctx, tx, videoID)
		if err != nil {
			return err
		}

		var key string
		err = tx.QueryRowContext(ctx, `delete from video.captions where video_id = $1 and language = $2
			returning object_key`, videoID.String(), lang).
			Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			return models.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("video: delete caption: %w", err)
		}

		if queued, err = queueDeletion(ctx, tx, key, ""); err != nil {
			return err
		}

		return s.enqueueUpdated(ctx, tx, v, videocontract.VideoField_VIDEO_FIELD_CAPTIONS)
	})
	if err != nil {
		return err
	}

	s.removeObjects(ctx, []uuid.UUID{queued})

	return nil
}

const thumbnailColumns = `id, video_id, kind, object_key, selected, created_at`

func (s *Service) queryThumbnails(
	ctx context.Context,
	q pg.Querier,
	query string,
	args ...any,
) ([]*models.Thumbnail, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("video: query thumbnails: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*models.Thumbnail
	for rows.Next() {
		var (
			t    models.Thumbnail
			kind string
		)
		if err := rows.Scan(pg.UUID(&t.ID), pg.UUID(&t.VideoID), &kind, &t.ObjectKey, &t.Selected,
			&t.CreatedAt); err != nil {
			return nil, fmt.Errorf("video: scan thumbnail: %w", err)
		}
		t.Kind = models.ThumbnailKind(kind)
		t.URL = s.blob.PublicURL(t.ObjectKey)
		out = append(out, &t)
	}

	return out, rows.Err()
}

// syncGenerated records the thumbnails transcode wrote under the video's
// prefix, and selects the first if nothing is selected. transcode announces
// no thumbnails, so the store is where they are found.
func (s *Service) syncGenerated(ctx context.Context, q pg.Querier, videoID uuid.UUID) error {
	var keys []string
	for obj, err := range s.blob.List(ctx, thumbnailPrefix(videoID)) {
		if err != nil {
			return fmt.Errorf("video: list thumbnails: %w", err)
		}
		name := path.Base(obj.Key)
		if path.Ext(name) != ".jpg" || strings.HasPrefix(name, UploadedThumbnailPrefix) {
			continue
		}
		keys = append(keys, obj.Key)
	}

	for _, key := range keys {
		if _, err := q.ExecContext(ctx, `insert into video.thumbnails
			(id, video_id, kind, object_key, created_at) values ($1, $2, 'generated', $3, $4)
			on conflict (video_id, object_key) do nothing`,
			uuid.NewV7().String(), videoID.String(), key, s.clock()); err != nil {
			return fmt.Errorf("video: record thumbnail: %w", err)
		}
	}

	if _, err := q.ExecContext(ctx, `update video.thumbnails set selected = true
		where id = (select id from video.thumbnails where video_id = $1 and kind = 'generated'
			order by object_key limit 1)
		and not exists (select 1 from video.thumbnails where video_id = $1 and selected)`,
		videoID.String()); err != nil {
		return fmt.Errorf("video: select thumbnail: %w", err)
	}

	return nil
}

// ListThumbnails returns every candidate, generated ones first.
func (s *Service) ListThumbnails(
	ctx context.Context,
	videoID uuid.UUID,
) ([]*models.Thumbnail, error) {
	const query = `select ` + thumbnailColumns + ` from video.thumbnails where video_id = $1
		order by kind, object_key`

	thumbs, err := s.queryThumbnails(ctx, s.db, query, videoID.String())
	if err != nil {
		return nil, err
	}

	for _, t := range thumbs {
		if t.Kind == models.ThumbnailGenerated {
			return thumbs, nil
		}
	}

	// None recorded yet: discovery on job.completed may have failed, or
	// transcode may still be writing. Look again.
	if err := s.syncGenerated(ctx, s.db, videoID); err != nil {
		s.logger.WarnContext(ctx, "could not discover generated thumbnails",
			"video_id", videoID.String(), "error", err)
		return thumbs, nil
	}

	return s.queryThumbnails(ctx, s.db, query, videoID.String())
}

// selectThumbnail makes key the video's only selected thumbnail.
func (s *Service) selectThumbnail(
	ctx context.Context,
	tx *sql.Tx,
	v *models.Video,
	key string,
) (*models.Thumbnail, error) {
	if _, err := tx.ExecContext(ctx, `update video.thumbnails set selected = false
		where video_id = $1 and selected`, v.ID.String()); err != nil {
		return nil, fmt.Errorf("video: clear thumbnail: %w", err)
	}

	selected, err := s.queryThumbnails(ctx, tx, `update video.thumbnails set selected = true
		where video_id = $1 and object_key = $2 returning `+thumbnailColumns, v.ID.String(), key)
	if err != nil {
		return nil, err
	}
	if len(selected) == 0 {
		return nil, models.ErrNotFound
	}

	if err := s.enqueueUpdated(
		ctx,
		tx,
		v,
		videocontract.VideoField_VIDEO_FIELD_THUMBNAIL,
	); err != nil {
		return nil, err
	}

	return selected[0], nil
}

// SetThumbnail selects the image at objectKey, which must already be in the
// video's thumbnail prefix. A key not yet known is recorded as uploaded.
func (s *Service) SetThumbnail(
	ctx context.Context,
	videoID uuid.UUID,
	objectKey string,
) (*models.Thumbnail, error) {
	prefix := thumbnailPrefix(videoID)
	name, ok := strings.CutPrefix(objectKey, prefix)
	if !ok || name == "" || strings.Contains(name, "/") || path.Ext(name) != ".jpg" ||
		strings.HasPrefix(name, ".") {
		return nil, models.Invalid(
			"objectKey",
			"a thumbnail must be a .jpg directly under %s",
			prefix,
		)
	}
	// A creator's upload is checked for what a pre-signed PUT could not
	// enforce; a generated one is transcode's, and trusted.
	uploaded := strings.HasPrefix(name, UploadedThumbnailPrefix)
	var err error
	if uploaded {
		err = s.checkUpload(ctx, objectKey, ThumbnailContentType, MaxThumbnailBytes)
	} else {
		err = s.checkObject(ctx, objectKey)
	}
	if err != nil {
		return nil, err
	}

	var t *models.Thumbnail
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		v, err := lockVideo(ctx, tx, videoID)
		if err != nil {
			return err
		}

		kind := models.ThumbnailUploaded
		if !uploaded {
			kind = models.ThumbnailGenerated
		}
		if _, err := tx.ExecContext(
			ctx,
			`insert into video.thumbnails
			(id, video_id, kind, object_key, created_at) values ($1, $2, $3, $4, $5)
			on conflict (video_id, object_key) do nothing`,
			uuid.NewV7().
				String(),
			videoID.String(),
			string(kind),
			objectKey,
			s.clock(),
		); err != nil {
			return fmt.Errorf("video: record thumbnail: %w", err)
		}

		t, err = s.selectThumbnail(ctx, tx, v, objectKey)
		return err
	})

	return t, err
}

// ResetThumbnail reverts to the first generated thumbnail.
func (s *Service) ResetThumbnail(
	ctx context.Context,
	videoID uuid.UUID,
) (*models.Thumbnail, error) {
	var t *models.Thumbnail
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		v, err := lockVideo(ctx, tx, videoID)
		if err != nil {
			return err
		}

		if err := s.syncGenerated(ctx, tx, videoID); err != nil {
			return err
		}

		var key string
		err = tx.QueryRowContext(ctx, `select object_key from video.thumbnails
			where video_id = $1 and kind = 'generated' order by object_key limit 1`,
			videoID.String()).Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			return models.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("video: find generated thumbnail: %w", err)
		}

		t, err = s.selectThumbnail(ctx, tx, v, key)
		return err
	})

	return t, err
}
