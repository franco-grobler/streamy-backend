package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/engagement"
	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

var (
	_ models.Ratings       = (*Store)(nil)
	_ models.Subscriptions = (*Store)(nil)
	_ models.History       = (*Store)(nil)
)

// Store implements the module's interfaces over the engagement schema.
type Store struct {
	db     *sql.DB
	outbox *outbox.Outbox
}

// NewStore returns a Store writing events to ob.
func NewStore(db *sql.DB, ob *outbox.Outbox) *Store {
	return &Store{db: db, outbox: ob}
}

// ContractRating converts a rating to its published form.
func ContractRating(r models.Rating) engagementcontract.Rating {
	switch r {
	case models.RatingLike:
		return engagementcontract.Rating_RATING_LIKE
	case models.RatingDislike:
		return engagementcontract.Rating_RATING_DISLIKE
	default:
		return engagementcontract.Rating_RATING_NONE
	}
}

// refuseErased fails a write by a user whose account has been deleted.
func refuseErased(ctx context.Context, q pg.Querier, user uuid.UUID) error {
	var erased bool
	if err := q.QueryRowContext(ctx,
		`select exists (select 1 from engagement.erased_users where user_id = $1)`, user.String(),
	).Scan(&erased); err != nil {
		return fmt.Errorf("check erased: %w", err)
	}
	if erased {
		return models.ErrErased
	}

	return nil
}

// SetRating implements models.Ratings.
//
// The counters move by the difference between the previous rating and the
// new one, applied as UPDATE ... SET n = n + d in the same transaction, so two
// concurrent writes cannot both read a count and write it back.
func (s *Store) SetRating(
	ctx context.Context,
	viewer, video uuid.UUID,
	r models.Rating,
) (*models.VideoStats, error) {
	var (
		stats *models.VideoStats
		prev  models.Rating
	)

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := refuseErased(ctx, tx, viewer); err != nil {
			return err
		}

		var err error
		if prev, err = writeRating(ctx, tx, viewer, video, r); err != nil {
			return err
		}

		if prev != r {
			likes, dislikes := delta(prev, r)
			if err := moveVideoCounters(ctx, tx, video, 0, likes, dislikes); err != nil {
				return err
			}

			if err := s.outbox.Enqueue(ctx, tx, engagementcontract.SubjectRatingChanged,
				&engagementcontract.EngagementRatingChanged{
					VideoId:    video.String(),
					ViewerId:   viewer.String(),
					Previous:   ContractRating(prev),
					Current:    ContractRating(r),
					OccurredAt: timestamppb.Now(),
				}); err != nil {
				return err
			}
		}

		found, err := getStats(ctx, tx, []uuid.UUID{video})
		if err != nil {
			return err
		}
		stats = found[video]

		return nil
	})

	kind := string(r)
	if kind == "" {
		kind = "none"
	}
	outcome := "changed"
	switch {
	case err != nil:
		outcome = "failed"
	case prev == r:
		outcome = "unchanged"
	}
	engagement.Ratings.Add(ctx, 1, metric.WithAttributes(
		attribute.String("kind", kind), attribute.String("outcome", outcome)))

	if err != nil {
		return nil, err
	}

	return stats, nil
}

// writeRating stores r and returns the rating it replaced.
//
// A first rating is an insert, which concurrent first ratings serialise on
// through the primary key; a change locks the existing row before reading
// it, so the previous value the counters are moved from is the one actually
// replaced.
func writeRating(
	ctx context.Context,
	tx *sql.Tx,
	viewer, video uuid.UUID,
	r models.Rating,
) (models.Rating, error) {
	if r == models.RatingNone {
		var old string
		err := tx.QueryRowContext(ctx, `
			delete from engagement.ratings where viewer_id = $1 and video_id = $2
			returning rating`, viewer.String(), video.String(),
		).Scan(&old)
		if errors.Is(err, sql.ErrNoRows) {
			return models.RatingNone, nil
		}
		if err != nil {
			return "", fmt.Errorf("delete rating: %w", err)
		}

		return models.Rating(old), nil
	}

	// A concurrent delete can remove the row between the conflicting insert
	// and the lock, so the pair is retried; it settles on the second pass.
	for {
		res, err := tx.ExecContext(ctx, `
			insert into engagement.ratings (viewer_id, video_id, rating)
			values ($1, $2, $3) on conflict do nothing`,
			viewer.String(), video.String(), string(r),
		)
		if err != nil {
			return "", fmt.Errorf("insert rating: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return models.RatingNone, nil
		}

		var old string
		err = tx.QueryRowContext(ctx, `
			select rating from engagement.ratings
			where viewer_id = $1 and video_id = $2 for update`,
			viewer.String(), video.String(),
		).Scan(&old)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("lock rating: %w", err)
		}

		if old != string(r) {
			if _, err := tx.ExecContext(ctx, `
				update engagement.ratings set rating = $3, updated_at = now()
				where viewer_id = $1 and video_id = $2`,
				viewer.String(), video.String(), string(r),
			); err != nil {
				return "", fmt.Errorf("update rating: %w", err)
			}
		}

		return models.Rating(old), nil
	}
}

// delta is how far a change from prev to next moves the like and dislike
// counters.
func delta(prev, next models.Rating) (likes, dislikes int64) {
	switch prev {
	case models.RatingLike:
		likes--
	case models.RatingDislike:
		dislikes--
	}

	switch next {
	case models.RatingLike:
		likes++
	case models.RatingDislike:
		dislikes++
	}

	return likes, dislikes
}

// moveVideoCounters adds to a video's counters, creating the row on first
// use. The update is relative and runs under the row lock the upsert takes.
func moveVideoCounters(
	ctx context.Context,
	tx *sql.Tx,
	video uuid.UUID,
	views, likes, dislikes int64,
) error {
	if _, err := tx.ExecContext(ctx, `
		insert into engagement.video_counters as c (video_id, views, likes, dislikes)
		values ($1, $2, $3, $4)
		on conflict (video_id) do update set
			views = c.views + excluded.views,
			likes = c.likes + excluded.likes,
			dislikes = c.dislikes + excluded.dislikes`,
		video.String(), views, likes, dislikes,
	); err != nil {
		return fmt.Errorf("move video counters: %w", err)
	}

	return nil
}

// moveChannelCounters adds to a channel's counters, as moveVideoCounters does.
func moveChannelCounters(
	ctx context.Context,
	tx *sql.Tx,
	channel uuid.UUID,
	subscribers, views int64,
) error {
	if _, err := tx.ExecContext(ctx, `
		insert into engagement.channel_counters as c (channel_id, subscribers, views)
		values ($1, $2, $3)
		on conflict (channel_id) do update set
			subscribers = c.subscribers + excluded.subscribers,
			views = c.views + excluded.views`,
		channel.String(), subscribers, views,
	); err != nil {
		return fmt.Errorf("move channel counters: %w", err)
	}

	return nil
}

// GetStats implements models.Ratings.
func (s *Store) GetStats(
	ctx context.Context,
	videos []uuid.UUID,
) (map[uuid.UUID]*models.VideoStats, error) {
	return getStats(ctx, s.db, videos)
}

func getStats(
	ctx context.Context,
	q pg.Querier,
	videos []uuid.UUID,
) (map[uuid.UUID]*models.VideoStats, error) {
	out := make(map[uuid.UUID]*models.VideoStats, len(videos))
	if len(videos) == 0 {
		return out, nil
	}

	rows, err := q.QueryContext(ctx, `
		select v.id, coalesce(c.views, 0), coalesce(c.likes, 0), coalesce(c.dislikes, 0)
		from unnest($1::uuid[]) as v (id)
		left join engagement.video_counters c on c.video_id = v.id`,
		pg.UUIDs(videos),
	)
	if err != nil {
		return nil, fmt.Errorf("get stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var st models.VideoStats
		if err := rows.Scan(pg.UUID(&st.VideoID), &st.Views, &st.Likes, &st.Dislikes); err != nil {
			return nil, fmt.Errorf("scan stats: %w", err)
		}
		out[st.VideoID] = &st
	}

	return out, rows.Err()
}

// GetViewerRatings implements models.Ratings.
func (s *Store) GetViewerRatings(
	ctx context.Context,
	viewer uuid.UUID,
	videos []uuid.UUID,
) (map[uuid.UUID]models.Rating, error) {
	out := map[uuid.UUID]models.Rating{}
	if len(videos) == 0 {
		return out, nil
	}

	rows, err := s.db.QueryContext(ctx, `
		select video_id, rating from engagement.ratings
		where viewer_id = $1 and video_id = any($2::uuid[])`,
		viewer.String(), pg.UUIDs(videos),
	)
	if err != nil {
		return nil, fmt.Errorf("get viewer ratings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			video  uuid.UUID
			rating string
		)
		if err := rows.Scan(pg.UUID(&video), &rating); err != nil {
			return nil, fmt.Errorf("scan viewer rating: %w", err)
		}
		out[video] = models.Rating(rating)
	}

	return out, rows.Err()
}

// Subscribe implements models.Subscriptions. Only the transition increments
// the counter and publishes subscription.created, so notifications does not
// greet the creator twice for a double-tapped button.
func (s *Store) Subscribe(
	ctx context.Context,
	subscriber, channel uuid.UUID,
) (*models.Subscription, error) {
	sub := models.Subscription{ChannelID: channel, SubscriberID: subscriber}
	created := false

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := refuseErased(ctx, tx, subscriber); err != nil {
			return err
		}

		err := tx.QueryRowContext(ctx, `
			insert into engagement.subscriptions (id, channel_id, subscriber_id)
			values ($1, $2, $3)
			on conflict (channel_id, subscriber_id) do nothing
			returning id, created_at`,
			uuid.NewV7().String(), channel.String(), subscriber.String(),
		).Scan(pg.UUID(&sub.ID), &sub.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			if err := tx.QueryRowContext(ctx, `
				select id, created_at from engagement.subscriptions
				where channel_id = $1 and subscriber_id = $2`,
				channel.String(), subscriber.String(),
			).Scan(pg.UUID(&sub.ID), &sub.CreatedAt); err != nil {
				return fmt.Errorf("read subscription: %w", err)
			}

			return nil
		}
		if err != nil {
			return fmt.Errorf("insert subscription: %w", err)
		}

		created = true
		if err := moveChannelCounters(ctx, tx, channel, 1, 0); err != nil {
			return err
		}

		return s.outbox.Enqueue(ctx, tx, engagementcontract.SubjectSubscriptionCreated,
			&engagementcontract.EngagementSubscriptionCreated{
				ChannelId:    channel.String(),
				SubscriberId: subscriber.String(),
				OccurredAt:   timestamppb.New(sub.CreatedAt),
			})
	})
	if err != nil {
		return nil, err
	}

	if created {
		engagement.Subscriptions.Add(ctx, 1,
			metric.WithAttributes(attribute.String("action", "created")))
	}

	return &sub, nil
}

// Unsubscribe implements models.Subscriptions.
func (s *Store) Unsubscribe(ctx context.Context, subscriber, channel uuid.UUID) error {
	deleted := false

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var id uuid.UUID
		err := tx.QueryRowContext(ctx, `
			delete from engagement.subscriptions
			where channel_id = $1 and subscriber_id = $2
			returning id`,
			channel.String(), subscriber.String(),
		).Scan(pg.UUID(&id))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete subscription: %w", err)
		}

		deleted = true
		if err := moveChannelCounters(ctx, tx, channel, -1, 0); err != nil {
			return err
		}

		return s.outbox.Enqueue(ctx, tx, engagementcontract.SubjectSubscriptionDeleted,
			&engagementcontract.EngagementSubscriptionDeleted{
				ChannelId:    channel.String(),
				SubscriberId: subscriber.String(),
				OccurredAt:   timestamppb.Now(),
			})
	})
	if err != nil {
		return err
	}

	if deleted {
		engagement.Subscriptions.Add(ctx, 1,
			metric.WithAttributes(attribute.String("action", "deleted")))
	}

	return nil
}

// SubscriberCount implements models.Subscriptions.
func (s *Store) SubscriberCount(ctx context.Context, channel uuid.UUID) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`select subscribers from engagement.channel_counters where channel_id = $1`,
		channel.String(),
	).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("subscriber count: %w", err)
	}

	return n, nil
}

// SubscriberIDs implements models.Subscriptions.
//
// The walk is a range scan of the (channel_id, subscriber_id) unique index
// starting after the cursor, so every page costs the same however deep into a
// million subscribers it is, and the cursor is a subscriber id that stays
// valid across restarts and concurrent writes.
func (s *Store) SubscriberIDs(
	ctx context.Context,
	channel uuid.UUID,
	cursor string,
	limit int,
) (models.Page[uuid.UUID], error) {
	start := time.Now()
	defer func() {
		engagement.SubscriberPageDuration.Record(ctx, time.Since(start).Seconds())
	}()

	after, ok, err := parseIDCursor(cursor)
	if err != nil {
		return models.Page[uuid.UUID]{}, err
	}

	var from any
	if ok {
		from = after.String()
	}

	rows, err := s.db.QueryContext(ctx, `
		select subscriber_id from engagement.subscriptions
		where channel_id = $1 and ($2::uuid is null or subscriber_id > $2::uuid)
		order by subscriber_id
		limit $3`,
		channel.String(), from, limit+1,
	)
	if err != nil {
		return models.Page[uuid.UUID]{}, fmt.Errorf("subscriber ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := models.Page[uuid.UUID]{Items: make([]uuid.UUID, 0, limit)}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(pg.UUID(&id)); err != nil {
			return models.Page[uuid.UUID]{}, fmt.Errorf("scan subscriber id: %w", err)
		}
		page.Items = append(page.Items, id)
	}
	if err := rows.Err(); err != nil {
		return models.Page[uuid.UUID]{}, fmt.Errorf("subscriber ids: %w", err)
	}

	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.Next = idCursor(page.Items[limit-1])
	}

	return page, nil
}

// GetSubscription implements models.Subscriptions. It reads the
// subscriptions_pair unique index, so it costs one index probe however many
// channels the subscriber follows.
func (s *Store) GetSubscription(
	ctx context.Context,
	subscriber, channel uuid.UUID,
) (*models.Subscription, error) {
	sub := models.Subscription{ChannelID: channel, SubscriberID: subscriber}
	err := s.db.QueryRowContext(ctx, `
		select id, created_at from engagement.subscriptions
		where channel_id = $1 and subscriber_id = $2`,
		channel.String(), subscriber.String(),
	).Scan(pg.UUID(&sub.ID), &sub.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotSubscribed
	}
	if err != nil {
		return nil, fmt.Errorf("get subscription: %w", err)
	}

	return &sub, nil
}

// ListSubscriptions implements models.Subscriptions.
func (s *Store) ListSubscriptions(
	ctx context.Context,
	subscriber uuid.UUID,
	cursor string,
	limit int,
) (models.Page[models.Subscription], error) {
	at, id, ok, err := parseTimeCursor(cursor)
	if err != nil {
		return models.Page[models.Subscription]{}, err
	}

	var fromAt, fromID any
	if ok {
		fromAt, fromID = at, id.String()
	}

	rows, err := s.db.QueryContext(ctx, `
		select id, channel_id, subscriber_id, created_at from engagement.subscriptions
		where subscriber_id = $1
			and ($2::timestamptz is null or (created_at, id) < ($2::timestamptz, $3::uuid))
		order by created_at desc, id desc
		limit $4`,
		subscriber.String(), fromAt, fromID, limit+1,
	)
	if err != nil {
		return models.Page[models.Subscription]{}, fmt.Errorf("list subscriptions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := models.Page[models.Subscription]{Items: []models.Subscription{}}
	for rows.Next() {
		var sub models.Subscription
		if err := rows.Scan(
			pg.UUID(&sub.ID), pg.UUID(&sub.ChannelID), pg.UUID(&sub.SubscriberID), &sub.CreatedAt,
		); err != nil {
			return models.Page[models.Subscription]{}, fmt.Errorf("scan subscription: %w", err)
		}
		page.Items = append(page.Items, sub)
	}
	if err := rows.Err(); err != nil {
		return models.Page[models.Subscription]{}, fmt.Errorf("list subscriptions: %w", err)
	}

	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.Next = timeCursor(last.CreatedAt, last.ID)
	}

	return page, nil
}

// Subscribed implements models.Subscriptions.
func (s *Store) Subscribed(
	ctx context.Context,
	subscriber uuid.UUID,
	channels []uuid.UUID,
) (map[uuid.UUID]bool, error) {
	out := make(map[uuid.UUID]bool, len(channels))
	for _, c := range channels {
		out[c] = false
	}
	if len(channels) == 0 {
		return out, nil
	}

	rows, err := s.db.QueryContext(ctx, `
		select channel_id from engagement.subscriptions
		where subscriber_id = $1 and channel_id = any($2::uuid[])`,
		subscriber.String(), pg.UUIDs(channels),
	)
	if err != nil {
		return nil, fmt.Errorf("subscribed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var c uuid.UUID
		if err := rows.Scan(pg.UUID(&c)); err != nil {
			return nil, fmt.Errorf("scan subscribed: %w", err)
		}
		out[c] = true
	}

	return out, rows.Err()
}

// ListHistory implements models.History.
func (s *Store) ListHistory(
	ctx context.Context,
	viewer uuid.UUID,
	cursor string,
	limit int,
) (models.Page[models.HistoryEntry], error) {
	at, id, ok, err := parseTimeCursor(cursor)
	if err != nil {
		return models.Page[models.HistoryEntry]{}, err
	}

	var fromAt, fromID any
	if ok {
		fromAt, fromID = at, id.String()
	}

	rows, err := s.db.QueryContext(ctx, `
		select video_id, watched_at from engagement.history
		where viewer_id = $1
			and ($2::timestamptz is null or (watched_at, video_id) < ($2::timestamptz, $3::uuid))
		order by watched_at desc, video_id desc
		limit $4`,
		viewer.String(), fromAt, fromID, limit+1,
	)
	if err != nil {
		return models.Page[models.HistoryEntry]{}, fmt.Errorf("list history: %w", err)
	}
	defer func() { _ = rows.Close() }()

	page := models.Page[models.HistoryEntry]{Items: []models.HistoryEntry{}}
	for rows.Next() {
		var e models.HistoryEntry
		if err := rows.Scan(pg.UUID(&e.VideoID), &e.WatchedAt); err != nil {
			return models.Page[models.HistoryEntry]{}, fmt.Errorf("scan history: %w", err)
		}
		page.Items = append(page.Items, e)
	}
	if err := rows.Err(); err != nil {
		return models.Page[models.HistoryEntry]{}, fmt.Errorf("list history: %w", err)
	}

	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[limit-1]
		page.Next = timeCursor(last.WatchedAt, last.VideoID)
	}

	return page, nil
}

// DeleteHistoryEntry implements models.History.
func (s *Store) DeleteHistoryEntry(ctx context.Context, viewer, video uuid.UUID) error {
	if _, err := s.db.ExecContext(ctx,
		`delete from engagement.history where viewer_id = $1 and video_id = $2`,
		viewer.String(), video.String(),
	); err != nil {
		return fmt.Errorf("delete history entry: %w", err)
	}

	return nil
}

// ClearHistory implements models.History. It records when, so a view that
// happened before the clear and is delivered after it is not written back.
func (s *Store) ClearHistory(ctx context.Context, viewer uuid.UUID) error {
	return pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`delete from engagement.history where viewer_id = $1`, viewer.String(),
		); err != nil {
			return fmt.Errorf("clear history: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `
			insert into engagement.history_settings (viewer_id, cleared_at)
			values ($1, now())
			on conflict (viewer_id) do update set cleared_at = now(), updated_at = now()`,
			viewer.String(),
		); err != nil {
			return fmt.Errorf("record history cleared: %w", err)
		}

		return nil
	})
}

// SetHistoryPaused implements models.History.
func (s *Store) SetHistoryPaused(ctx context.Context, viewer uuid.UUID, paused bool) (bool, error) {
	var stored bool
	if err := s.db.QueryRowContext(ctx, `
		insert into engagement.history_settings (viewer_id, paused) values ($1, $2)
		on conflict (viewer_id) do update set paused = excluded.paused, updated_at = now()
		returning paused`,
		viewer.String(), paused,
	).Scan(&stored); err != nil {
		return false, fmt.Errorf("set history paused: %w", err)
	}

	return stored, nil
}

// HistoryPaused implements models.History. A viewer without a settings row
// is recorded, as RecordView treats them.
func (s *Store) HistoryPaused(ctx context.Context, viewer uuid.UUID) (bool, error) {
	var paused bool
	err := s.db.QueryRowContext(ctx,
		`select paused from engagement.history_settings where viewer_id = $1`,
		viewer.String(),
	).Scan(&paused)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("history paused: %w", err)
	}

	return paused, nil
}
