package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/lib/pq"

	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// The projections the consumed events build. Each runs inside the
// transaction that also records the event as processed, so a redelivery is
// a no-op, and each is written so that arrival order does not matter: the
// metadata and visibility of a video keep the occurred_at they were set at
// and ignore anything older; counters and affinities apply differences that
// sum to the same total in any order.

func pgTextArray(values []string) any { return pq.StringArray(values) }

// Published is what streamy.video.published tells this module.
type Published struct {
	VideoID, ChannelID uuid.UUID
	CategoryID         *uuid.UUID
	DurationSeconds    int32
	PublishedAt        time.Time
	Visibility         models.Visibility
	OccurredAt         time.Time
}

func deleted(ctx context.Context, tx *sql.Tx, video uuid.UUID) (bool, error) {
	var gone bool
	err := tx.QueryRowContext(ctx, `select exists (select 1 from recommendation.deleted_videos
		where video_id = $1)`, video.String()).Scan(&gone)

	return gone, err
}

// ApplyPublished adds a video to the candidate pool and seeds its features.
// A deleted video stays deleted.
func (s *Store) ApplyPublished(ctx context.Context, tx *sql.Tx, p Published) error {
	if gone, err := deleted(ctx, tx, p.VideoID); err != nil || gone {
		return err
	}
	_, err := tx.ExecContext(ctx, `insert into recommendation.items as i (video_id, channel_id,
			category_id, duration_seconds, published_at, visibility, metadata_at, visibility_at)
		values ($1, $2, $3, $4, $5, $6, $7, $7)
		on conflict (video_id) do update set
			channel_id = excluded.channel_id,
			published_at = coalesce(i.published_at, excluded.published_at),
			category_id = case when i.metadata_at is null or i.metadata_at < excluded.metadata_at
				then excluded.category_id else i.category_id end,
			duration_seconds = case when i.metadata_at is null or i.metadata_at < excluded.metadata_at
				then excluded.duration_seconds else i.duration_seconds end,
			metadata_at = greatest(i.metadata_at, excluded.metadata_at),
			visibility = case when i.visibility_at is null or i.visibility_at < excluded.visibility_at
				then excluded.visibility else i.visibility end,
			visibility_at = greatest(i.visibility_at, excluded.visibility_at),
			updated_at = now()`,
		p.VideoID.String(), p.ChannelID.String(), pg.Nullable(p.CategoryID), p.DurationSeconds,
		p.PublishedAt, string(p.Visibility), p.OccurredAt)
	if err != nil {
		return fmt.Errorf("apply published: %w", err)
	}

	return nil
}

// ApplyUpdated refreshes the features derived from metadata, unless a newer
// change has already been applied. An update may arrive before the video's
// publication; the row it creates stays out of the pool until then.
func (s *Store) ApplyUpdated(
	ctx context.Context,
	tx *sql.Tx,
	video uuid.UUID,
	category *uuid.UUID,
	duration int32,
	at time.Time,
) error {
	if gone, err := deleted(ctx, tx, video); err != nil || gone {
		return err
	}
	_, err := tx.ExecContext(ctx, `insert into recommendation.items as i (video_id, category_id,
			duration_seconds, metadata_at) values ($1, $2, $3, $4)
		on conflict (video_id) do update set category_id = excluded.category_id,
			duration_seconds = excluded.duration_seconds, metadata_at = excluded.metadata_at,
			updated_at = now()
		where i.metadata_at is null or i.metadata_at < excluded.metadata_at`,
		video.String(), pg.Nullable(category), duration, at)
	if err != nil {
		return fmt.Errorf("apply updated: %w", err)
	}

	return nil
}

// ApplyVisibility adds a video to the pool or drops it, unless a newer
// change has already been applied.
func (s *Store) ApplyVisibility(
	ctx context.Context,
	tx *sql.Tx,
	video uuid.UUID,
	channel *uuid.UUID,
	v models.Visibility,
	at time.Time,
) error {
	if gone, err := deleted(ctx, tx, video); err != nil || gone {
		return err
	}
	_, err := tx.ExecContext(ctx, `insert into recommendation.items as i (video_id, channel_id,
			visibility, visibility_at) values ($1, $2, $3, $4)
		on conflict (video_id) do update set visibility = excluded.visibility,
			visibility_at = excluded.visibility_at,
			channel_id = coalesce(i.channel_id, excluded.channel_id), updated_at = now()
		where i.visibility_at is null or i.visibility_at < excluded.visibility_at`,
		video.String(), pg.Nullable(channel), string(v), at)
	if err != nil {
		return fmt.Errorf("apply visibility: %w", err)
	}

	return nil
}

// ApplyDeleted drops a video from the pool, its features and co-visitation,
// and remembers the deletion.
func (s *Store) ApplyDeleted(ctx context.Context, tx *sql.Tx, video uuid.UUID, at time.Time) error {
	for _, q := range []string{
		`delete from recommendation.items where video_id = $1`,
		`delete from recommendation.covisitation where video_id = $1 or related_id = $1`,
		`delete from recommendation.trending where video_id = $1`,
		`delete from recommendation.views where video_id = $1`,
		`delete from recommendation.ratings where video_id = $1`,
		`delete from recommendation.suppressions where kind = 'video' and target_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, video.String()); err != nil {
			return fmt.Errorf("apply deleted: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `insert into recommendation.deleted_videos (video_id,
		deleted_at) values ($1, $2) on conflict do nothing`, video.String(), at); err != nil {
		return fmt.Errorf("record deletion: %w", err)
	}

	return nil
}

// itemContext is what an interaction needs to know about its video.
func itemContext(
	ctx context.Context,
	tx *sql.Tx,
	video uuid.UUID,
) (channel, category *uuid.UUID, err error) {
	err = tx.QueryRowContext(ctx, `select channel_id, category_id from recommendation.items
		where video_id = $1`, video.String()).Scan(pg.NullUUID(&channel), pg.NullUUID(&category))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}

	return channel, category, err
}

// resetAfter reports whether the viewer reset their model after at, in
// which case an interaction at at no longer belongs to it.
func resetAfter(ctx context.Context, tx *sql.Tx, viewer uuid.UUID, at time.Time) (bool, error) {
	var reset sql.NullTime
	err := tx.QueryRowContext(ctx, `select reset_at from recommendation.viewers
		where viewer_id = $1`, viewer.String()).Scan(&reset)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	return reset.Valid && !at.After(reset.Time), err
}

// affinity adds an interaction's contribution to one interest. The stored
// weight is its value at ref_at: a newer event decays it forward and adds;
// an older one adds its own contribution decayed back. Either way the
// result is the sum of every contribution decayed to the same instant, so
// arrival order does not change it.
func (s *Store) affinity(
	ctx context.Context, tx *sql.Tx, viewer uuid.UUID, kind string, target uuid.UUID,
	delta float64, at time.Time,
) error {
	half := s.config.Signals.HalfLife.Seconds()
	if _, err := tx.ExecContext(ctx, `insert into recommendation.affinities as a (viewer_id, kind,
			target_id, weight, ref_at, last_seen_at) values ($1, $2, $3, $4, $5, $5)
		on conflict (viewer_id, kind, target_id) do update set
			weight = case when excluded.ref_at > a.ref_at
				then `+decayed("a.weight", "a.ref_at", "excluded.ref_at", "$6")+` + excluded.weight
				else a.weight + `+decayed("excluded.weight", "excluded.ref_at", "a.ref_at", "$6")+` end,
			ref_at = greatest(a.ref_at, excluded.ref_at),
			last_seen_at = greatest(a.last_seen_at, excluded.last_seen_at)`,
		viewer.String(), kind, target.String(), delta, at, half); err != nil {
		return fmt.Errorf("apply affinity: %w", err)
	}

	limit := s.config.Signals.MaxCategories
	if kind == "channel" {
		limit = s.config.Signals.MaxChannels
	}
	// Bounded per viewer: the weakest interests beyond the limit go, and of
	// two equally weak the one seen longer ago, so a new interest is not
	// evicted the moment it appears.
	if _, err := tx.ExecContext(ctx, `delete from recommendation.affinities
		where viewer_id = $1 and kind = $2 and target_id not in (
			select target_id from recommendation.affinities where viewer_id = $1 and kind = $2
			order by `+decayed("weight", "ref_at", "$3", "$4")+` desc, last_seen_at desc, target_id
			limit $5)`,
		viewer.String(), kind, at, half, limit); err != nil {
		return fmt.Errorf("bound affinities: %w", err)
	}

	return nil
}

// interest applies an interaction to the category and channel affinities,
// unless the viewer has reset their model since it happened.
func (s *Store) interest(
	ctx context.Context, tx *sql.Tx, viewer uuid.UUID, channel, category *uuid.UUID,
	delta float64, at time.Time,
) error {
	if delta == 0 {
		return nil
	}
	if reset, err := resetAfter(ctx, tx, viewer, at); err != nil || reset {
		return err
	}
	if category != nil {
		if err := s.affinity(ctx, tx, viewer, "category", *category, delta, at); err != nil {
			return err
		}
	}
	if channel != nil {
		return s.affinity(ctx, tx, viewer, "channel", *channel, delta, at)
	}

	return nil
}

// View is what streamy.playback.view.recorded tells this module.
type View struct {
	EventID   uuid.UUID
	VideoID   uuid.UUID
	ChannelID *uuid.UUID
	ViewerID  *uuid.UUID
	ClientID  string
	At        time.Time
}

// ApplyView counts a view towards the video's popularity, keeps it for
// velocity, co-visitation and the watched filter, and — for a signed-in
// viewer — towards their interests.
func (s *Store) ApplyView(ctx context.Context, tx *sql.Tx, v View) error {
	if gone, err := deleted(ctx, tx, v.VideoID); err != nil || gone {
		return err
	}
	key := "client:" + v.ClientID
	if v.ViewerID != nil {
		key = v.ViewerID.String()
	}
	if _, err := tx.ExecContext(ctx, `insert into recommendation.views (event_id, viewer_key,
		viewer_id, video_id, viewed_at) values ($1, $2, $3, $4, $5) on conflict do nothing`,
		v.EventID.String(), key, pg.Nullable(v.ViewerID), v.VideoID.String(), v.At); err != nil {
		return fmt.Errorf("record view: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `update recommendation.items set views = views + 1,
		updated_at = now() where video_id = $1`, v.VideoID.String()); err != nil {
		return fmt.Errorf("count view: %w", err)
	}
	if v.ViewerID == nil {
		return nil
	}

	channel, category, err := itemContext(ctx, tx, v.VideoID)
	if err != nil {
		return fmt.Errorf("read item: %w", err)
	}
	if channel == nil {
		channel = v.ChannelID
	}

	return s.interest(ctx, tx, *v.ViewerID, channel, category, s.config.Signals.ViewWeight, v.At)
}

// Rating is a rating's value: "like", "dislike" or "" for none.
type Rating string

// The ratings.
const (
	RatingNone    Rating = ""
	RatingLike    Rating = "like"
	RatingDislike Rating = "dislike"
)

func (r Rating) counts() (likes, dislikes int) {
	switch r {
	case RatingLike:
		return 1, 0
	case RatingDislike:
		return 0, 1
	default:
		return 0, 0
	}
}

func (s *Store) ratingWeight(r Rating) float64 {
	switch r {
	case RatingLike:
		return s.config.Signals.LikeWeight
	case RatingDislike:
		return s.config.Signals.DislikeWeight
	default:
		return 0
	}
}

// ApplyRating moves the video's counters and the viewer's interests by the
// difference between the previous and current rating — differences that
// telescope, so a late event cannot leave the totals wrong — and keeps the
// latest rating for velocity. A counter may dip below zero while an event is
// outstanding; clamping it would break the telescoping, so the popularity
// term clamps instead.
func (s *Store) ApplyRating(
	ctx context.Context,
	tx *sql.Tx,
	viewer, video uuid.UUID,
	previous, current Rating,
	at time.Time,
) error {
	if gone, err := deleted(ctx, tx, video); err != nil || gone {
		return err
	}
	pl, pd := previous.counts()
	cl, cd := current.counts()
	if _, err := tx.ExecContext(ctx, `update recommendation.items
		set likes = likes + $2, dislikes = dislikes + $3,
			updated_at = now() where video_id = $1`, video.String(), cl-pl, cd-pd); err != nil {
		return fmt.Errorf("count rating: %w", err)
	}

	if current == RatingNone {
		_, err := tx.ExecContext(ctx, `delete from recommendation.ratings
			where viewer_id = $1 and video_id = $2 and rated_at < $3`,
			viewer.String(), video.String(), at)
		if err != nil {
			return fmt.Errorf("clear rating: %w", err)
		}
	} else if _, err := tx.ExecContext(ctx, `insert into recommendation.ratings as r (viewer_id,
			video_id, rating, rated_at) values ($1, $2, $3, $4)
		on conflict (viewer_id, video_id) do update set rating = excluded.rating,
			rated_at = excluded.rated_at where r.rated_at < excluded.rated_at`,
		viewer.String(), video.String(), string(current), at); err != nil {
		return fmt.Errorf("record rating: %w", err)
	}

	channel, category, err := itemContext(ctx, tx, video)
	if err != nil {
		return fmt.Errorf("read item: %w", err)
	}
	delta := s.ratingWeight(current) - s.ratingWeight(previous)

	return s.interest(ctx, tx, viewer, channel, category, delta, at)
}

// ApplySubscription records that a viewer started or stopped following a
// channel, unless a newer change has been applied, and moves their interest
// in it.
func (s *Store) ApplySubscription(
	ctx context.Context, tx *sql.Tx, viewer, channel uuid.UUID, active bool, at time.Time,
) error {
	var applied int
	err := tx.QueryRowContext(ctx, `insert into recommendation.subscriptions as s (viewer_id,
			channel_id, active, changed_at) values ($1, $2, $3, $4)
		on conflict (viewer_id, channel_id) do update set active = excluded.active,
			changed_at = excluded.changed_at where s.changed_at < excluded.changed_at
		returning 1`, viewer.String(), channel.String(), active, at).Scan(&applied)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("apply subscription: %w", err)
	}

	// The interest moves either way: creation and deletion are equal and
	// opposite, so their sum is right whichever arrived first.
	delta := s.config.Signals.SubscribeWeight
	if !active {
		delta = -delta
	}

	return s.interest(ctx, tx, viewer, &channel, nil, delta, at)
}

// DeleteViewer erases a deleted user's signals, sources and suppressions,
// and the channels they owned from everyone else's.
func (s *Store) DeleteViewer(
	ctx context.Context,
	tx *sql.Tx,
	user uuid.UUID,
	channels []uuid.UUID,
) error {
	for _, q := range []string{
		`delete from recommendation.affinities where viewer_id = $1`,
		`delete from recommendation.viewers where viewer_id = $1`,
		`delete from recommendation.subscriptions where viewer_id = $1`,
		`delete from recommendation.suppressions where viewer_id = $1`,
		`delete from recommendation.views where viewer_id = $1`,
		`delete from recommendation.ratings where viewer_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, user.String()); err != nil {
			return fmt.Errorf("delete viewer: %w", err)
		}
	}
	if len(channels) == 0 {
		return nil
	}
	for _, q := range []string{
		`delete from recommendation.subscriptions where channel_id = any($1::uuid[])`,
		`delete from recommendation.affinities where kind = 'channel' and target_id = any($1::uuid[])`,
		`delete from recommendation.suppressions where kind = 'channel' and target_id = any($1::uuid[])`,
	} {
		if _, err := tx.ExecContext(ctx, q, pg.UUIDs(channels)); err != nil {
			return fmt.Errorf("delete viewer channels: %w", err)
		}
	}

	return nil
}
