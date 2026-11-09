package services

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"uuid"

	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// unavailable wraps a port failure so the handler can answer 503.
func unavailable(port string, err error) error {
	return fmt.Errorf("%w: %s: %w", models.ErrUnavailable, port, err)
}

// channelFor finds the channel owner publishes under.
func (s *Service) channelFor(ctx context.Context, owner uuid.UUID) (uuid.UUID, error) {
	res, err := s.users.GetChannelForUser(ctx, &userscontract.GetChannelForUserRequest{
		UserId: owner.String(),
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return uuid.UUID{}, models.ErrNoChannel
		}

		return uuid.UUID{}, unavailable("users.GetChannelForUser", err)
	}

	if res.GetChannel() == nil {
		return uuid.UUID{}, models.ErrNoChannel
	}

	id, ok := parseID(res.GetChannel().GetId())
	if !ok {
		return uuid.UUID{}, fmt.Errorf(
			"video: users returned channel id %q",
			res.GetChannel().GetId(),
		)
	}

	return id, nil
}

func (s *Service) checkCategory(ctx context.Context, id *uuid.UUID) error {
	if id == nil {
		return nil
	}

	ok, err := categoryExists(ctx, s.db, *id)
	if err != nil {
		return err
	}
	if !ok {
		return models.Invalid("categoryId", "no category with id %s", id)
	}

	return nil
}

// dedupe drops repeated tags, keeping the first occurrence's position.
func dedupe(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}

	return out
}

// CreateVideo creates a draft attributed to the caller's channel and opens
// an upload session against it.
func (s *Service) CreateVideo(
	ctx context.Context,
	owner uuid.UUID,
	in models.NewVideo,
) (*models.Video, *models.Upload, error) {
	channel, err := s.channelFor(ctx, owner)
	if err != nil {
		return nil, nil, err
	}
	if err := s.checkCategory(ctx, in.CategoryID); err != nil {
		return nil, nil, err
	}

	now := s.clock()
	v := &models.Video{
		ID:            uuid.NewV7(),
		ChannelID:     channel,
		OwnerID:       owner,
		Title:         in.Title,
		Description:   in.Description,
		CategoryID:    in.CategoryID,
		Tags:          dedupe(in.Tags),
		Status:        models.StatusDraft,
		Visibility:    models.VisibilityPrivate,
		AgeRestricted: in.AgeRestricted,
		Filename:      in.Filename,
		ContentType:   in.ContentType,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	up, err := s.openUpload(ctx, v, in.SizeBytes, in.ContentType, 0, func(tx *sql.Tx) error {
		return insertVideo(ctx, tx, v)
	})
	if err != nil {
		return nil, nil, err
	}

	return v, up, nil
}

// ListVideos returns one page and whether another follows. A signed-in
// viewer whose restricted mode is on sees no age-restricted video they do
// not own. users is asked only when the page holds such a video, and the
// page is then read again without them, so that it is still full.
func (s *Service) ListVideos(
	ctx context.Context,
	f models.VideoFilter,
) ([]*models.Video, bool, error) {
	limit := max(f.Limit, 1)
	videos, err := s.listPage(ctx, f, limit, false)
	if err == nil && slices.ContainsFunc(videos, func(v *models.Video) bool {
		return v.RestrictedFor(f.Viewer)
	}) && s.RestrictedMode(ctx, *f.Viewer) {
		videos, err = s.listPage(ctx, f, limit, true)
	}
	if err != nil {
		return nil, false, err
	}

	if len(videos) > limit {
		return videos[:limit], true, nil
	}

	return videos, false, nil
}

// listPage reads up to limit+1 videos for f, leaving out age-restricted
// videos the viewer does not own when restricted is set.
func (s *Service) listPage(
	ctx context.Context,
	f models.VideoFilter,
	limit int,
	restricted bool,
) ([]*models.Video, error) {
	var statusArg any
	if f.Status != nil {
		statusArg = string(*f.Status)
	}

	return queryVideos(ctx, s.db, `select `+videoColumns+` from video.videos v
		where ($1::uuid is null or v.channel_id = $1)
		  and ($2::text is null or v.status = $2)
		  and ($3::uuid is null or v.category_id = $3)
		  and ($4::uuid is null or v.id < $4)
		  and (v.owner_id = $5 or (v.status = 'published' and v.visibility = 'public'
		    and not ($7 and v.age_restricted)))
		order by v.id desc
		limit $6`,
		pg.Nullable(f.ChannelID), statusArg, pg.Nullable(f.CategoryID), pg.Nullable(f.After),
		pg.Nullable(f.Viewer), limit+1, restricted,
	)
}

// GetVideo returns a video whatever its visibility.
func (s *Service) GetVideo(ctx context.Context, id uuid.UUID) (*models.Video, error) {
	return getVideo(ctx, s.db, id, false)
}

// RestrictedMode asks users whether viewer's restricted mode is on. With no
// answer, because the call failed or users holds no profile for the viewer,
// it is on: guessing wrong the other way shows a viewer what they asked not
// to see (docs/design/users.md). Callers ask only once an age-restricted
// video a signed-in viewer does not own is in play, so most requests never
// call.
func (s *Service) RestrictedMode(ctx context.Context, viewer uuid.UUID) bool {
	res, err := s.users.GetViewerPreferences(ctx, &userscontract.GetViewerPreferencesRequest{
		ViewerIds: []string{viewer.String()},
	})
	if err != nil {
		s.logger.WarnContext(ctx, "users could not say whether restricted mode is on; applying it",
			"viewer_id", viewer.String(), "error", err)
		return true
	}

	prefs, ok := res.GetPreferences()[viewer.String()]

	return !ok || prefs.GetRestrictedMode()
}

// GetVideosByID hydrates a batch, for the published port. Unknown ids are
// absent from the result.
func (s *Service) GetVideosByID(ctx context.Context, ids []uuid.UUID) ([]*models.Video, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	return queryVideos(ctx, s.db, `select `+videoColumns+` from video.videos v
		where v.id = any($1::uuid[])`, pg.UUIDs(ids))
}

// RecordHydration records the size of one GetVideos batch.
func (s *Service) RecordHydration(ctx context.Context, n int) {
	s.metrics.batchSize.Record(ctx, int64(n))
}

// UpdateVideo changes metadata, publishing video.updated with the fields
// that actually moved.
func (s *Service) UpdateVideo(
	ctx context.Context,
	id uuid.UUID,
	p models.VideoPatch,
) (*models.Video, error) {
	if err := s.checkCategory(ctx, p.CategoryID); err != nil {
		return nil, err
	}

	var v *models.Video
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if v, err = getVideo(ctx, tx, id, true); err != nil {
			return err
		}

		var changed []videocontract.VideoField
		if p.Title != nil && *p.Title != v.Title {
			v.Title = *p.Title
			changed = append(changed, videocontract.VideoField_VIDEO_FIELD_TITLE)
		}
		if p.Description != nil && *p.Description != v.Description {
			v.Description = *p.Description
			changed = append(changed, videocontract.VideoField_VIDEO_FIELD_DESCRIPTION)
		}
		if p.CategoryID != nil && (v.CategoryID == nil || *v.CategoryID != *p.CategoryID) {
			v.CategoryID = p.CategoryID
			changed = append(changed, videocontract.VideoField_VIDEO_FIELD_CATEGORY)
		}
		if p.Tags != nil {
			if tags := dedupe(*p.Tags); !slices.Equal(tags, v.Tags) {
				v.Tags = tags
				changed = append(changed, videocontract.VideoField_VIDEO_FIELD_TAGS)
			}
		}
		if p.AgeRestricted != nil && *p.AgeRestricted != v.AgeRestricted {
			v.AgeRestricted = *p.AgeRestricted
			changed = append(changed, videocontract.VideoField_VIDEO_FIELD_AGE_RESTRICTED)
		}

		if len(changed) == 0 {
			return nil
		}

		v.UpdatedAt = s.clock()
		if _, err := tx.ExecContext(ctx, `update video.videos set title = $2, description = $3,
			category_id = $4, tags = $5, age_restricted = $6, updated_at = $7 where id = $1`,
			v.ID.String(), v.Title, v.Description, pg.Nullable(v.CategoryID),
			pq.StringArray(v.Tags), v.AgeRestricted, v.UpdatedAt); err != nil {
			return fmt.Errorf("video: update video: %w", err)
		}

		return s.enqueueUpdated(ctx, tx, v, changed...)
	})

	return v, err
}

// DeleteVideo removes the video's rows, publishes video.deleted, and then
// removes the objects it referenced: rows before objects, so the store may
// hold an orphan but never the reverse.
func (s *Service) DeleteVideo(ctx context.Context, id uuid.UUID) error {
	var queued []uuid.UUID
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		v, err := getVideo(ctx, tx, id, true)
		if err != nil {
			return err
		}

		queued, err = s.deleteVideo(ctx, tx, v)
		return err
	})
	if err != nil {
		return err
	}

	s.removeObjects(ctx, queued)

	return nil
}

// deleteVideo deletes a locked video's rows inside tx and queues the
// objects only this module wrote: the source, captions, and uploaded
// thumbnails. Generated thumbnails and renditions are transcode's, which
// cleans them up on video.deleted.
func (s *Service) deleteVideo(
	ctx context.Context,
	tx *sql.Tx,
	v *models.Video,
) ([]uuid.UUID, error) {
	if err := models.Transition(v.Status, models.StatusDeleted); err != nil {
		return nil, err
	}

	type pending struct{ key, multipart string }
	objects := []pending{{key: blob.Keys.Source(v.ID.String())}}

	rows, err := tx.QueryContext(ctx, `
		select object_key, multipart_id from video.uploads where video_id = $1 and status = 'open'
		union all
		select object_key, '' from video.captions where video_id = $1
		union all
		select object_key, '' from video.thumbnails where video_id = $1 and kind = 'uploaded'`,
		v.ID.String())
	if err != nil {
		return nil, fmt.Errorf("video: collect objects: %w", err)
	}
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.key, &p.multipart); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("video: collect objects: %w", err)
		}
		objects = append(objects, p)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("video: collect objects: %w", err)
	}

	// A completed upload's source is the same key as the open multipart
	// upload's would be: abort the latter first, so a late part cannot
	// recreate the object after it is deleted.
	slices.SortStableFunc(objects, func(a, b pending) int {
		switch {
		case a.multipart != "" && b.multipart == "":
			return -1
		case a.multipart == "" && b.multipart != "":
			return 1
		}
		return 0
	})

	queued := make([]uuid.UUID, 0, len(objects))
	for _, o := range objects {
		id, err := queueDeletion(ctx, tx, o.key, o.multipart)
		if err != nil {
			return nil, err
		}
		queued = append(queued, id)
	}

	if _, err := tx.ExecContext(
		ctx,
		`delete from video.videos where id = $1`,
		v.ID.String(),
	); err != nil {
		return nil, fmt.Errorf("video: delete video: %w", err)
	}

	s.recordTransition(ctx, v.Status, models.StatusDeleted)

	if err := s.outbox.Enqueue(ctx, tx, videocontract.SubjectDeleted, &videocontract.VideoDeleted{
		VideoId:    v.ID.String(),
		ChannelId:  v.ChannelID.String(),
		OccurredAt: timestampNow(s),
	}); err != nil {
		return nil, err
	}

	return queued, nil
}

// PublishVideo publishes a ready video now, or records that it is to be
// published when it is ready, or at a scheduled time.
func (s *Service) PublishVideo(
	ctx context.Context,
	id uuid.UUID,
	req models.PublishRequest,
) (*models.Video, error) {
	var v *models.Video
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if v, err = getVideo(ctx, tx, id, true); err != nil {
			return err
		}

		now := s.clock()
		due := req.ScheduledAt == nil || !req.ScheduledAt.After(now)

		switch v.Status {
		case models.StatusFailed:
			return models.Conflict("the video failed encoding and cannot be published")
		case models.StatusPublished:
			if !due {
				return models.Conflict("the video is already published")
			}
			if req.Visibility != nil {
				return s.changeVisibility(ctx, tx, v, *req.Visibility)
			}
			return nil
		}

		target := v.Visibility
		if req.Visibility != nil {
			target = *req.Visibility
		} else if target == models.VisibilityPrivate {
			target = models.VisibilityPublic
		}

		// Visibility on a video nobody else can see yet is not observable,
		// so it changes without an event; video.published carries it.
		v.Visibility = target
		v.PublishRequested = true
		v.ScheduledAt = nil
		if !due {
			v.ScheduledAt = req.ScheduledAt
		}
		v.UpdatedAt = now
		if _, err := tx.ExecContext(ctx, `update video.videos set visibility = $2,
			publish_requested = true, scheduled_at = $3, updated_at = $4 where id = $1`,
			v.ID.String(), string(v.Visibility), nullTime(v.ScheduledAt), now); err != nil {
			return fmt.Errorf("video: request publication: %w", err)
		}

		if v.Status == models.StatusReady && due {
			return s.publish(ctx, tx, v)
		}

		return nil
	})

	return v, err
}

// publish moves a locked, ready video to published and announces it.
func (s *Service) publish(ctx context.Context, tx *sql.Tx, v *models.Video) error {
	if err := s.transition(ctx, tx, v, models.StatusPublished); err != nil {
		return err
	}

	now := s.clock()
	v.PublishedAt = &now
	v.PublishRequested = false
	v.ScheduledAt = nil
	if _, err := tx.ExecContext(ctx, `update video.videos set published_at = $2,
		publish_requested = false, scheduled_at = null where id = $1`,
		v.ID.String(), now); err != nil {
		return fmt.Errorf("video: publish: %w", err)
	}

	return s.enqueuePublished(ctx, tx, v)
}

// SetVisibility changes who may see the video.
func (s *Service) SetVisibility(
	ctx context.Context,
	id uuid.UUID,
	vis models.Visibility,
) (*models.Video, error) {
	var v *models.Video
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if v, err = getVideo(ctx, tx, id, true); err != nil {
			return err
		}

		return s.changeVisibility(ctx, tx, v, vis)
	})

	return v, err
}

// changeVisibility publishes visibility.changed in either direction once
// the video is published: before then nobody but its owner can see it, so
// no other module holds anything to invalidate.
func (s *Service) changeVisibility(
	ctx context.Context,
	tx *sql.Tx,
	v *models.Video,
	vis models.Visibility,
) error {
	if v.Visibility == vis {
		return nil
	}

	previous := v.Visibility
	v.Visibility = vis
	v.UpdatedAt = s.clock()
	if _, err := tx.ExecContext(ctx,
		`update video.videos set visibility = $2, updated_at = $3 where id = $1`,
		v.ID.String(), string(vis), v.UpdatedAt); err != nil {
		return fmt.Errorf("video: set visibility: %w", err)
	}

	if v.Status != models.StatusPublished {
		return nil
	}

	return s.enqueueVisibility(ctx, tx, v, previous)
}

// TranscodeStatus proxies transcode's GetJobStatus.
func (s *Service) TranscodeStatus(
	ctx context.Context,
	id uuid.UUID,
) (*transcodecontract.JobStatus, error) {
	res, err := s.transcode.GetJobStatus(ctx, &transcodecontract.GetJobStatusRequest{
		VideoId: id.String(),
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, models.ErrNotFound
		}

		return nil, unavailable("transcode.GetJobStatus", err)
	}

	if res.GetJob() == nil {
		return nil, models.ErrNotFound
	}

	return res.GetJob(), nil
}

// ListCategories returns the fixed category list in display order.
func (s *Service) ListCategories(ctx context.Context) ([]*models.Category, error) {
	rows, err := s.db.QueryContext(ctx,
		`select id, name, slug, position from video.categories order by position, id`)
	if err != nil {
		return nil, fmt.Errorf("video: list categories: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*models.Category
	for rows.Next() {
		var c models.Category
		if err := rows.Scan(pg.UUID(&c.ID), &c.Name, &c.Slug, &c.Position); err != nil {
			return nil, fmt.Errorf("video: scan category: %w", err)
		}
		out = append(out, &c)
	}

	return out, rows.Err()
}
