package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// ContractVisibility maps a visibility onto the published enum.
func ContractVisibility(v models.Visibility) videocontract.Visibility {
	switch v {
	case models.VisibilityPublic:
		return videocontract.Visibility_VISIBILITY_PUBLIC
	case models.VisibilityUnlisted:
		return videocontract.Visibility_VISIBILITY_UNLISTED
	case models.VisibilityPrivate:
		return videocontract.Visibility_VISIBILITY_PRIVATE
	}

	return videocontract.Visibility_VISIBILITY_UNSPECIFIED
}

func categoryString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}

	return id.String()
}

func (s *Service) enqueuePublished(ctx context.Context, tx *sql.Tx, v *models.Video) error {
	return s.outbox.Enqueue(ctx, tx, videocontract.SubjectPublished, &videocontract.VideoPublished{
		VideoId:         v.ID.String(),
		ChannelId:       v.ChannelID.String(),
		CategoryId:      categoryString(v.CategoryID),
		DurationSeconds: v.Duration,
		PublishedAt:     timestamppb.New(*v.PublishedAt),
		Visibility:      ContractVisibility(v.Visibility),
		OccurredAt:      timestamppb.New(s.clock()),
		AgeRestricted:   v.AgeRestricted,
	})
}

func (s *Service) enqueueUpdated(
	ctx context.Context,
	tx *sql.Tx,
	v *models.Video,
	fields ...videocontract.VideoField,
) error {
	return s.outbox.Enqueue(ctx, tx, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
		VideoId:         v.ID.String(),
		ChangedFields:   fields,
		CategoryId:      categoryString(v.CategoryID),
		DurationSeconds: v.Duration,
		OccurredAt:      timestamppb.New(s.clock()),
		AgeRestricted:   v.AgeRestricted,
	})
}

func (s *Service) enqueueVisibility(
	ctx context.Context,
	tx *sql.Tx,
	v *models.Video,
	previous models.Visibility,
) error {
	return s.outbox.Enqueue(ctx, tx, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId:    v.ID.String(),
			ChannelId:  v.ChannelID.String(),
			Previous:   ContractVisibility(previous),
			Current:    ContractVisibility(v.Visibility),
			OccurredAt: timestamppb.New(s.clock()),
		})
}

// occurredAt is when the event's change happened: the payload's own
// timestamp, or the envelope's when the payload carries none.
func occurredAt(ts *timestamppb.Timestamp, msg bus.Message) time.Time {
	if ts != nil && ts.IsValid() && !ts.AsTime().IsZero() {
		return ts.AsTime().UTC().Truncate(time.Microsecond)
	}

	return msg.OccurredAt.UTC().Truncate(time.Microsecond)
}

// transcodeTarget locks the video a transcode event is about. A nil video
// means the event is to be acknowledged and dropped: the id is malformed,
// the video is gone, or the event is older than one already applied.
func (s *Service) transcodeTarget(
	ctx context.Context,
	tx *sql.Tx,
	subject, videoID string,
	at time.Time,
) (*models.Video, error) {
	id, ok := parseID(videoID)
	if !ok {
		s.logger.WarnContext(ctx, "transcode event names no valid video", "subject", subject,
			"video_id", videoID)
		return nil, nil
	}

	v, err := getVideo(ctx, tx, id, true)
	if errors.Is(err, models.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if v.TranscodeEventAt != nil && at.Before(*v.TranscodeEventAt) {
		s.logger.DebugContext(ctx, "ignoring a stale transcode event", "subject", subject,
			"video_id", videoID, "occurred_at", at, "applied", *v.TranscodeEventAt)
		return nil, nil
	}

	return v, nil
}

// enterProcessing moves an uploaded video to processing, which every job
// event implies: delivery is unordered, so progress or completion can
// arrive before the start. It reports false, after logging, for a video in
// a state no job event applies to.
func (s *Service) enterProcessing(
	ctx context.Context,
	tx *sql.Tx,
	v *models.Video,
	subject string,
) (bool, error) {
	switch v.Status {
	case models.StatusUploaded:
		return true, s.transition(ctx, tx, v, models.StatusProcessing)
	case models.StatusProcessing:
		return true, nil
	default:
		s.logger.InfoContext(ctx, "ignoring a transcode event the video's state rules out",
			"subject", subject, "video_id", v.ID.String(), "status", string(v.Status))
		return false, nil
	}
}

func (s *Service) recordJob(
	ctx context.Context,
	tx *sql.Tx,
	v *models.Video,
	state transcodecontract.JobState,
	progress float32,
	at time.Time,
) error {
	_, err := tx.ExecContext(ctx, `update video.videos set transcode_state = $2,
		transcode_progress = $3, transcode_event_at = $4, updated_at = $5 where id = $1`,
		v.ID.String(), JobStateName(state), progress, at, s.clock())
	if err != nil {
		return fmt.Errorf("video: record transcode progress: %w", err)
	}

	return nil
}

// JobStateName is the API's name for a job state: "encoding" for
// JOB_STATE_ENCODING, and empty for an unspecified state.
func JobStateName(state transcodecontract.JobState) string {
	if state == transcodecontract.JobState_JOB_STATE_UNSPECIFIED {
		return ""
	}

	return strings.ToLower(strings.TrimPrefix(state.String(), "JOB_STATE_"))
}

// OnJobStarted moves an uploaded video to processing.
func (s *Service) OnJobStarted(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *transcodecontract.TranscodeJobStarted,
) error {
	at := occurredAt(p.GetOccurredAt(), msg)
	v, err := s.transcodeTarget(ctx, tx, msg.Subject, p.GetVideoId(), at)
	if err != nil || v == nil {
		return err
	}

	if ok, err := s.enterProcessing(ctx, tx, v, msg.Subject); err != nil || !ok {
		return err
	}

	return s.recordJob(ctx, tx, v, transcodecontract.JobState_JOB_STATE_LEASED, 0, at)
}

// OnJobProgressed records the progress the creator sees.
func (s *Service) OnJobProgressed(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *transcodecontract.TranscodeJobProgressed,
) error {
	at := occurredAt(p.GetOccurredAt(), msg)
	v, err := s.transcodeTarget(ctx, tx, msg.Subject, p.GetVideoId(), at)
	if err != nil || v == nil {
		return err
	}

	if ok, err := s.enterProcessing(ctx, tx, v, msg.Subject); err != nil || !ok {
		return err
	}

	return s.recordJob(ctx, tx, v, p.GetState(), min(max(p.GetProgress(), 0), 1), at)
}

// OnJobCompleted moves a processing video to ready, and publishes it if
// publication was requested and any scheduled time has passed.
func (s *Service) OnJobCompleted(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *transcodecontract.TranscodeJobCompleted,
) error {
	at := occurredAt(p.GetOccurredAt(), msg)
	v, err := s.transcodeTarget(ctx, tx, msg.Subject, p.GetVideoId(), at)
	if err != nil || v == nil {
		return err
	}

	if ok, err := s.enterProcessing(ctx, tx, v, msg.Subject); err != nil || !ok {
		return err
	}

	if err := s.transition(ctx, tx, v, models.StatusReady); err != nil {
		return err
	}
	if err := s.recordJob(
		ctx,
		tx,
		v,
		transcodecontract.JobState_JOB_STATE_COMPLETED,
		1,
		at,
	); err != nil {
		return err
	}

	v.Duration = max(p.GetDurationSeconds(), 0)
	if _, err := tx.ExecContext(ctx, `update video.videos set duration_seconds = $2 where id = $1`,
		v.ID.String(), v.Duration); err != nil {
		return fmt.Errorf("video: record duration: %w", err)
	}

	// Thumbnails are a nicety; a store that cannot be listed now must not
	// hold the video back from ready. ListThumbnails retries the discovery.
	if err := s.syncGenerated(ctx, tx, v.ID); err != nil {
		s.logger.WarnContext(ctx, "could not discover generated thumbnails",
			"video_id", v.ID.String(), "error", err)
	}

	if v.PublishRequested && (v.ScheduledAt == nil || !v.ScheduledAt.After(s.clock())) {
		return s.publish(ctx, tx, v)
	}

	return nil
}

// OnJobFailed moves the video to failed, with the reason the creator sees.
func (s *Service) OnJobFailed(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *transcodecontract.TranscodeJobFailed,
) error {
	at := occurredAt(p.GetOccurredAt(), msg)
	v, err := s.transcodeTarget(ctx, tx, msg.Subject, p.GetVideoId(), at)
	if err != nil || v == nil {
		return err
	}

	if !models.CanTransition(v.Status, models.StatusFailed) {
		s.logger.InfoContext(ctx, "ignoring a transcode failure the video's state rules out",
			"video_id", v.ID.String(), "status", string(v.Status))
		return nil
	}

	if err := s.transition(ctx, tx, v, models.StatusFailed); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `update video.videos set failure_reason = $2 where id = $1`,
		v.ID.String(), p.GetReason()); err != nil {
		return fmt.Errorf("video: record failure: %w", err)
	}

	return s.recordJob(
		ctx,
		tx,
		v,
		transcodecontract.JobState_JOB_STATE_FAILED,
		v.TranscodeProgress,
		at,
	)
}

// OnProfileDeleted deletes every video of the deleted user's channels. The
// objects they referenced are queued and removed by the deletion sweep.
func (s *Service) OnProfileDeleted(
	ctx context.Context,
	tx *sql.Tx,
	_ bus.Message,
	p *userscontract.UsersProfileDeleted,
) error {
	owner, ok := parseID(p.GetUserId())
	if !ok {
		owner = uuid.UUID{}
	}

	channels := make([]uuid.UUID, 0, len(p.GetChannelIds()))
	for _, c := range p.GetChannelIds() {
		if id, ok := parseID(c); ok {
			channels = append(channels, id)
		}
	}

	videos, err := queryVideos(ctx, tx, `select `+videoColumns+` from video.videos v
		where v.owner_id = $1 or v.channel_id = any($2::uuid[]) order by v.id for update of v`,
		owner.String(), pg.UUIDs(channels))
	if err != nil {
		return err
	}

	for _, v := range videos {
		if _, err := s.deleteVideo(ctx, tx, v); err != nil {
			return err
		}
	}

	if len(videos) > 0 {
		s.logger.InfoContext(ctx, "deleted a removed user's videos",
			"user_id", p.GetUserId(), "videos", len(videos))
	}

	return nil
}
