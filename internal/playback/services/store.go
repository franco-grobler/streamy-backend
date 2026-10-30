package services

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/playback/models"
	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Store is the playback schema in Postgres.
type Store struct {
	db *sql.DB
	ob *outbox.Outbox
}

var _ models.Store = (*Store)(nil)

// NewStore returns the store over db, publishing through ob.
func NewStore(db *sql.DB, ob *outbox.Outbox) *Store { return &Store{db: db, ob: ob} }

// upsertSession only moves a session forward: flushes on different replicas
// can commit out of order, so an older state arriving late keeps the newer
// heartbeat, position, watch time and end that are already stored.
const upsertSession = `insert into playback.sessions (id, video_id, channel_id, viewer_id,
	client_id, device, started_at, last_heartbeat_at, ended_at, position_seconds, watched_seconds,
	buffering_seconds, view_threshold_seconds, view_recorded, updated_at)
	values ($1, $2, $3, $4, nullif($5, ''), $6, $7, $8, $9, $10, $11, $12, $13, $14, now())
	on conflict (id) do update set
		last_heartbeat_at = greatest(playback.sessions.last_heartbeat_at, excluded.last_heartbeat_at),
		ended_at = coalesce(playback.sessions.ended_at, excluded.ended_at),
		position_seconds = case
			when excluded.last_heartbeat_at is null then playback.sessions.position_seconds
			when playback.sessions.last_heartbeat_at is null
				or excluded.last_heartbeat_at >= playback.sessions.last_heartbeat_at
				then excluded.position_seconds
			else playback.sessions.position_seconds end,
		watched_seconds = greatest(playback.sessions.watched_seconds, excluded.watched_seconds),
		buffering_seconds = greatest(playback.sessions.buffering_seconds, excluded.buffering_seconds),
		view_recorded = playback.sessions.view_recorded or excluded.view_recorded,
		updated_at = now()`

const upsertPosition = `insert into playback.resume_positions
	(viewer_id, video_id, position_seconds, updated_at) values ($1, $2, $3, $4)
	on conflict (viewer_id, video_id) do update
	set position_seconds = excluded.position_seconds, updated_at = excluded.updated_at
	where playback.resume_positions.updated_at < excluded.updated_at`

// countView records a view unless the viewer was counted for the video
// within the window; it returns a row only when the view counts.
const countView = `insert into playback.recent_views (viewer_key, video_id, recorded_at)
	values ($1, $2, $3)
	on conflict (viewer_key, video_id) do update set recorded_at = excluded.recorded_at
	where playback.recent_views.recorded_at < excluded.recorded_at - make_interval(secs => $4)
	returning 1`

// writeAttempts bounds how often a flush is retried after Postgres aborts it
// as a deadlock victim or a serialisation failure.
const writeAttempts = 3

// lockOrder sorts a batch into the order its rows are locked in. Claims are
// exclusive when taken but not until the claiming flush commits, so two
// replicas' flushes can hold overlapping sessions, resume positions and
// recent views at once; written in arbitrary order they deadlock, which a
// load run did 130 times in three minutes. In one order, overlapping
// flushes queue behind each other instead.
func lockOrder(b models.Batch) {
	slices.SortFunc(b.Sessions, func(x, y models.SessionRecord) int {
		return bytes.Compare(x.ID[:], y.ID[:])
	})
	slices.SortFunc(b.Positions, func(x, y models.ResumePosition) int {
		if c := bytes.Compare(x.ViewerID[:], y.ViewerID[:]); c != 0 {
			return c
		}
		return bytes.Compare(x.VideoID[:], y.VideoID[:])
	})
	slices.SortFunc(b.Views, func(x, y models.View) int {
		if c := strings.Compare(x.Session.ViewerKey(), y.Session.ViewerKey()); c != 0 {
			return c
		}
		return bytes.Compare(x.Session.VideoID[:], y.Session.VideoID[:])
	})
}

// Write implements models.Store. A write Postgres aborts as a deadlock
// victim or a serialisation failure is retried, since the batch is
// unchanged and the next attempt usually succeeds.
func (s *Store) Write(
	ctx context.Context,
	b models.Batch,
	maxBatch int,
	dedupe time.Duration,
) ([]int, error) {
	lockOrder(b)

	var (
		sizes []int
		err   error
	)
	for attempt := 1; attempt <= writeAttempts; attempt++ {
		sizes, err = s.write(ctx, b, maxBatch, dedupe)
		if err == nil || !pg.IsTransient(err) || ctx.Err() != nil {
			break
		}
	}

	return sizes, err
}

func (s *Store) write(
	ctx context.Context,
	b models.Batch,
	maxBatch int,
	dedupe time.Duration,
) ([]int, error) {
	var sizes []int

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		sizes = nil

		for _, r := range b.Sessions {
			if _, err := tx.ExecContext(
				ctx,
				upsertSession,
				r.ID.String(),
				r.VideoID.String(),
				pg.Nullable(
					r.ChannelID,
				),
				pg.Nullable(r.ViewerID),
				r.ClientID,
				r.Device,
				r.StartedAt,
				r.LastHeartbeatAt,
				r.EndedAt,
				r.Position,
				r.Watched,
				r.Buffering,
				r.Threshold,
				r.ViewRecorded,
			); err != nil {
				return fmt.Errorf("write session: %w", err)
			}
		}

		for _, p := range b.Positions {
			if _, err := tx.ExecContext(
				ctx,
				upsertPosition,
				p.ViewerID.String(),
				p.VideoID.String(),
				p.Position,
				p.UpdatedAt,
			); err != nil {
				return fmt.Errorf("write resume position: %w", err)
			}
		}

		for _, ev := range b.Started {
			if err := s.ob.Enqueue(ctx, tx, contract.SubjectSessionStarted, ev); err != nil {
				return err
			}
		}

		for _, v := range b.Views {
			if err := s.view(ctx, tx, v, dedupe); err != nil {
				return err
			}
		}

		for start := 0; start < len(b.Heartbeats); start += maxBatch {
			chunk := b.Heartbeats[start:min(start+maxBatch, len(b.Heartbeats))]
			if err := s.ob.Enqueue(ctx, tx, contract.SubjectHeartbeatRecorded,
				&contract.PlaybackHeartbeatRecorded{Heartbeats: chunk}); err != nil {
				return err
			}
			sizes = append(sizes, len(chunk))
		}

		return nil
	})

	return sizes, err
}

func (s *Store) view(ctx context.Context, tx *sql.Tx, v models.View, dedupe time.Duration) error {
	var counted int
	err := tx.QueryRowContext(ctx, countView, v.Session.ViewerKey(), v.Session.VideoID.String(),
		v.At, dedupe.Seconds()).Scan(&counted)
	if errors.Is(err, sql.ErrNoRows) {
		// Watched again within the window: the same view.
		return nil
	}
	if err != nil {
		return fmt.Errorf("count view: %w", err)
	}

	ev := &contract.PlaybackViewRecorded{
		SessionId:  v.Session.ID.String(),
		VideoId:    v.Session.VideoID.String(),
		ClientId:   v.Session.ClientID,
		OccurredAt: timestamppb.New(v.At),
	}
	if v.Session.ChannelID != nil {
		ev.ChannelId = v.Session.ChannelID.String()
	}
	if v.Session.ViewerID != nil {
		ev.ViewerId, ev.ClientId = v.Session.ViewerID.String(), ""
	}

	return s.ob.Enqueue(ctx, tx, contract.SubjectViewRecorded, ev)
}

// Session implements models.Store.
func (s *Store) Session(ctx context.Context, id uuid.UUID) (*models.SessionRecord, error) {
	var r models.SessionRecord
	err := s.db.QueryRowContext(ctx, `select id, video_id, channel_id, viewer_id,
		coalesce(client_id, ''), device, started_at, last_heartbeat_at, ended_at, position_seconds,
		watched_seconds, buffering_seconds, view_threshold_seconds, view_recorded
		from playback.sessions where id = $1`, id.String()).Scan(
		pg.UUID(&r.ID), pg.UUID(&r.VideoID), pg.NullUUID(&r.ChannelID), pg.NullUUID(&r.ViewerID),
		&r.ClientID, &r.Device, &r.StartedAt, &r.LastHeartbeatAt, &r.EndedAt, &r.Position,
		&r.Watched, &r.Buffering, &r.Threshold, &r.ViewRecorded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load session: %w", err)
	}

	return &r, nil
}

// Position implements models.Store.
func (s *Store) Position(
	ctx context.Context,
	viewerID, videoID uuid.UUID,
) (*models.ResumePosition, error) {
	p := models.ResumePosition{ViewerID: viewerID, VideoID: videoID}
	err := s.db.QueryRowContext(ctx, `select position_seconds, updated_at from playback.resume_positions
		where viewer_id = $1 and video_id = $2`, viewerID.String(), videoID.String()).
		Scan(&p.Position, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read resume position: %w", err)
	}

	return &p, nil
}

// SetPosition implements models.Store.
func (s *Store) SetPosition(
	ctx context.Context,
	p models.ResumePosition,
) (*models.ResumePosition, error) {
	if _, err := s.db.ExecContext(ctx, upsertPosition, p.ViewerID.String(), p.VideoID.String(),
		p.Position, p.UpdatedAt); err != nil {
		return nil, fmt.Errorf("write resume position: %w", err)
	}

	return s.Position(ctx, p.ViewerID, p.VideoID)
}

// CloseSilent implements models.Store.
func (s *Store) CloseSilent(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `update playback.sessions
		set ended_at = coalesce(last_heartbeat_at, started_at), updated_at = now()
		where ended_at is null and coalesce(last_heartbeat_at, started_at) < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("close silent sessions: %w", err)
	}

	return res.RowsAffected()
}

// ApplyVisibility records a visibility change, reporting false when a newer
// one has already been applied.
func (s *Store) ApplyVisibility(
	ctx context.Context,
	tx *sql.Tx,
	videoID uuid.UUID,
	at time.Time,
) (bool, error) {
	var applied int
	err := tx.QueryRowContext(ctx, `insert into playback.video_visibility (video_id, changed_at)
		values ($1, $2) on conflict (video_id) do update set changed_at = excluded.changed_at
		where playback.video_visibility.changed_at < excluded.changed_at returning 1`,
		videoID.String(), at).Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	return err == nil, err
}

// EndVideoSessions ends the stored open sessions of a video.
func (s *Store) EndVideoSessions(ctx context.Context, tx *sql.Tx, videoID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `update playback.sessions set ended_at = now(), updated_at = now()
		where video_id = $1 and ended_at is null`, videoID.String())

	return err
}

// DeleteVideo removes every row about a video.
func (s *Store) DeleteVideo(ctx context.Context, tx *sql.Tx, videoID uuid.UUID) error {
	for _, q := range []string{
		`delete from playback.sessions where video_id = $1`,
		`delete from playback.resume_positions where video_id = $1`,
		`delete from playback.recent_views where video_id = $1`,
		`delete from playback.video_visibility where video_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, videoID.String()); err != nil {
			return fmt.Errorf("delete video rows: %w", err)
		}
	}

	return nil
}

// DeleteViewer removes every row about a user.
func (s *Store) DeleteViewer(ctx context.Context, tx *sql.Tx, userID uuid.UUID) error {
	for _, q := range []string{
		`delete from playback.sessions where viewer_id = $1`,
		`delete from playback.resume_positions where viewer_id = $1`,
		`delete from playback.recent_views where viewer_key = $1::text`,
	} {
		if _, err := tx.ExecContext(ctx, q, userID.String()); err != nil {
			return fmt.Errorf("delete viewer rows: %w", err)
		}
	}

	return nil
}
