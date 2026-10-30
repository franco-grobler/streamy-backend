package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/comments"
	"github.com/franco-grobler/streamy-backend/internal/comments/models"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

var (
	_ models.Comments   = (*Store)(nil)
	_ models.Moderation = (*Store)(nil)
)

// Store implements models.Comments and models.Moderation over the comments
// schema.
type Store struct {
	db     *sql.DB
	outbox *outbox.Outbox
	// suspected are lower-cased patterns that make a comment look like spam.
	suspected []string
}

// NewStore returns a Store writing events to ob. suspected are the patterns
// a channel holding suspected comments holds on.
func NewStore(db *sql.DB, ob *outbox.Outbox, suspected []string) *Store {
	lower := make([]string, 0, len(suspected))
	for _, p := range suspected {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			lower = append(lower, p)
		}
	}

	return &Store{db: db, outbox: ob, suspected: lower}
}

// commentColumns and commentFrom read a comment and, joined on $1, the
// viewer's own rating. selectComment is the two together; a query appends
// its own where clause.
const (
	commentColumns = `c.id, c.video_id, c.video_channel_id, c.author_channel_id, c.author_user_id,
		c.parent_id, c.reply_to_channel_id, c.text, c.state, c.edited, c.pinned, c.hearted,
		c.likes, c.dislikes, c.reply_count, c.created_at, c.updated_at,
		coalesce(r.rating, ''), c.score`
	commentFrom = `
	from comments.comments c
	left join comments.comment_ratings r on r.comment_id = c.id and r.user_id = $1::uuid
`
	selectComment = `select ` + commentColumns + commentFrom
)

type scanner interface{ Scan(dest ...any) error }

// scanComment reads a row of selectComment, plus whatever extra columns
// follow it.
func scanComment(row scanner, score *int64, extra ...any) (*models.Comment, error) {
	var (
		c             models.Comment
		state, rating string
		s             int64
	)
	if score == nil {
		score = &s
	}

	dest := append([]any{
		pg.UUID(&c.ID), pg.UUID(&c.VideoID), pg.UUID(&c.VideoChannelID),
		pg.UUID(&c.AuthorChannelID), pg.UUID(&c.AuthorUserID),
		pg.NullUUID(&c.ParentID), pg.NullUUID(&c.ReplyToChannelID), &c.Text, &state,
		&c.Edited, &c.Pinned, &c.Hearted, &c.Likes, &c.Dislikes, &c.ReplyCount,
		&c.CreatedAt, &c.UpdatedAt, &rating, score,
	}, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}

	c.State, c.ViewerRating = models.State(state), models.Rating(rating)
	return &c, nil
}

func viewerArg(viewer *uuid.UUID) any { return pg.Nullable(viewer) }

// Get implements models.Comments.
func (s *Store) Get(ctx context.Context, id uuid.UUID, viewer *uuid.UUID) (*models.Comment, error) {
	return get(ctx, s.db, id, viewer)
}

func get(
	ctx context.Context,
	q pg.Querier,
	id uuid.UUID,
	viewer *uuid.UUID,
) (*models.Comment, error) {
	c, err := scanComment(q.QueryRowContext(ctx, selectComment+` where c.id = $2`,
		viewerArg(viewer), id.String()), nil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get comment: %w", err)
	}

	return c, nil
}

// refuseErased fails a write by a user whose account has been deleted.
func refuseErased(ctx context.Context, q pg.Querier, user uuid.UUID) error {
	var erased bool
	if err := q.QueryRowContext(ctx,
		`select exists (select 1 from comments.erased_users where user_id = $1)`, user.String(),
	).Scan(&erased); err != nil {
		return fmt.Errorf("check erased: %w", err)
	}
	if erased {
		return models.ErrErased
	}

	return nil
}

// Create implements models.Comments.
//
// Every moderation check is a local row — the channel's policy, its blocked
// channels and words — so writing a comment never waits on another module.
func (s *Store) Create(ctx context.Context, nc models.NewComment) (*models.Comment, error) {
	var created *models.Comment

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := refuseErased(ctx, tx, nc.AuthorUserID); err != nil {
			return err
		}

		var deleted bool
		if err := tx.QueryRowContext(ctx,
			`select exists (select 1 from comments.deleted_videos where video_id = $1)`,
			nc.VideoID.String(),
		).Scan(&deleted); err != nil {
			return fmt.Errorf("check deleted video: %w", err)
		}
		if deleted {
			return models.ErrNotFound
		}

		if nc.ParentID != nil {
			// Locked for update, not share: the reply count is updated below,
			// and two replies each upgrading a share lock would deadlock.
			var (
				state  string
				parent *uuid.UUID
			)
			err := tx.QueryRowContext(ctx,
				`select state, parent_id from comments.comments where id = $1 for update`,
				nc.ParentID.String(),
			).Scan(&state, pg.NullUUID(&parent))
			if errors.Is(err, sql.ErrNoRows) ||
				(err == nil && models.State(state) != models.StatePublished) {
				return models.ErrNotFound
			}
			if err != nil {
				return fmt.Errorf("lock parent: %w", err)
			}
			if parent != nil {
				return models.ErrNotTopLevel
			}
		}

		state, reason, err := s.decide(ctx, tx, nc)
		if err != nil {
			return err
		}

		id := uuid.NewV7()
		if _, err := tx.ExecContext(ctx, `
			insert into comments.comments (id, video_id, video_channel_id, author_channel_id,
				author_user_id, parent_id, reply_to_channel_id, text, state)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			id.String(), nc.VideoID.String(), nc.VideoChannelID.String(),
			nc.AuthorChannelID.String(), nc.AuthorUserID.String(), pg.Nullable(nc.ParentID),
			pg.Nullable(nc.ReplyToChannelID), nc.Text, string(state),
		); err != nil {
			return fmt.Errorf("insert comment: %w", err)
		}

		if created, err = get(ctx, tx, id, nil); err != nil {
			return err
		}

		if state == models.StatePublished {
			return s.counted(ctx, tx, created, 1)
		}

		return s.enqueueModeration(ctx, tx, created, reason)
	})
	if err != nil {
		return nil, err
	}

	comments.Created.Add(
		ctx,
		1,
		metric.WithAttributes(attribute.String("outcome", string(created.State))),
	)

	return created, nil
}

// decide applies the channel's settings to a new comment: disabled refuses
// it, a blocked author, a blocked word or the policy holds it, and otherwise
// it is published.
func (s *Store) decide(
	ctx context.Context,
	tx *sql.Tx,
	nc models.NewComment,
) (models.State, models.Reason, error) {
	policy, holdSuspected := models.PolicyOpen, false
	var raw string
	err := tx.QueryRowContext(ctx,
		`select policy, hold_suspected from comments.channel_settings where channel_id = $1`,
		nc.VideoChannelID.String(),
	).Scan(&raw, &holdSuspected)
	switch {
	case err == nil:
		policy = models.Policy(raw)
	case !errors.Is(err, sql.ErrNoRows):
		return "", "", fmt.Errorf("read settings: %w", err)
	}

	if policy == models.PolicyDisabled {
		return "", "", models.ErrCommentsDisabled
	}

	var blockedAuthor, blockedWord bool
	if err := tx.QueryRowContext(ctx, `
		select
			exists (select 1 from comments.blocked_channels
				where channel_id = $1 and blocked_channel_id = $2),
			exists (select 1 from comments.blocked_words
				where channel_id = $1 and position(word in lower($3)) > 0)`,
		nc.VideoChannelID.String(), nc.AuthorChannelID.String(), nc.Text,
	).Scan(&blockedAuthor, &blockedWord); err != nil {
		return "", "", fmt.Errorf("check blocks: %w", err)
	}

	switch {
	case blockedAuthor:
		return models.StateHeld, models.ReasonBlockedAuthor, nil
	case blockedWord:
		return models.StateHeld, models.ReasonBlockedWord, nil
	case policy == models.PolicyHoldAll, holdSuspected && s.suspicious(nc.Text):
		return models.StateHeld, models.ReasonPolicy, nil
	default:
		return models.StatePublished, "", nil
	}
}

func (s *Store) suspicious(text string) bool {
	text = strings.ToLower(text)
	for _, p := range s.suspected {
		if strings.Contains(text, p) {
			return true
		}
	}

	return false
}

// counted moves the counts a comment entering (d = 1) or leaving (d = -1)
// the published state changes, and publishes the matching event. It is the
// one place publication is accounted for, so the counts and the events
// cannot disagree.
func (s *Store) counted(ctx context.Context, tx *sql.Tx, c *models.Comment, d int64) error {
	if _, err := tx.ExecContext(ctx, `
		insert into comments.video_counts as n (video_id, total) values ($1, $2)
		on conflict (video_id) do update set total = n.total + excluded.total`,
		c.VideoID.String(), d,
	); err != nil {
		return fmt.Errorf("move video count: %w", err)
	}

	var parentAuthor string
	if c.ParentID != nil {
		if err := tx.QueryRowContext(ctx, `
			update comments.comments set reply_count = reply_count + $2
			where id = $1 returning author_channel_id`,
			c.ParentID.String(), d,
		).Scan(&parentAuthor); err != nil {
			return fmt.Errorf("move reply count: %w", err)
		}
	}

	if d < 0 {
		return s.outbox.Enqueue(ctx, tx, commentscontract.SubjectCommentDeleted,
			&commentscontract.CommentsCommentDeleted{
				CommentId:      c.ID.String(),
				VideoId:        c.VideoID.String(),
				VideoChannelId: c.VideoChannelID.String(),
				OccurredAt:     timestamppb.Now(),
			})
	}

	created := &commentscontract.CommentsCommentCreated{
		CommentId:             c.ID.String(),
		VideoId:               c.VideoID.String(),
		VideoChannelId:        c.VideoChannelID.String(),
		AuthorChannelId:       c.AuthorChannelID.String(),
		ParentAuthorChannelId: parentAuthor,
		OccurredAt:            timestamppb.Now(),
	}
	if c.ParentID != nil {
		created.ParentId = c.ParentID.String()
	}

	return s.outbox.Enqueue(ctx, tx, commentscontract.SubjectCommentCreated, created)
}

// enqueueModeration puts a comment in its channel's queue and announces it.
// A comment already pending is not queued, or announced, twice.
func (s *Store) enqueueModeration(
	ctx context.Context,
	tx *sql.Tx,
	c *models.Comment,
	reason models.Reason,
) error {
	res, err := tx.ExecContext(ctx, `
		insert into comments.moderation_items (id, comment_id, channel_id, reason)
		values ($1, $2, $3, $4)
		on conflict (comment_id) where decided_at is null do nothing`,
		uuid.NewV7().String(), c.ID.String(), c.VideoChannelID.String(), string(reason),
	)
	if err != nil {
		return fmt.Errorf("queue comment: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}

	return s.outbox.Enqueue(ctx, tx, commentscontract.SubjectCommentFlagged,
		&commentscontract.CommentsCommentFlagged{
			CommentId:      c.ID.String(),
			VideoId:        c.VideoID.String(),
			VideoChannelId: c.VideoChannelID.String(),
			Cause:          flagCause(reason),
			OccurredAt:     timestamppb.Now(),
		})
}

func flagCause(r models.Reason) commentscontract.FlagCause {
	switch r {
	case models.ReasonBlockedWord:
		return commentscontract.FlagCause_FLAG_CAUSE_BLOCKED_WORD
	case models.ReasonBlockedAuthor:
		return commentscontract.FlagCause_FLAG_CAUSE_BLOCKED_AUTHOR
	case models.ReasonReported:
		return commentscontract.FlagCause_FLAG_CAUSE_REPORTED
	default:
		return commentscontract.FlagCause_FLAG_CAUSE_POLICY
	}
}

// ListThread implements models.Comments: one indexed range scan, pinned
// comments first, whichever the order.
func (s *Store) ListThread(
	ctx context.Context,
	q models.ThreadQuery,
) (models.Page[models.Comment], error) {
	tag, key, order := "recency", "c.created_at", "c.created_at"
	if q.Sort != models.SortRecency {
		tag, key, order = "relevance", "c.score", "c.score"
	}

	from, err := decodeCursor(tag, q.Cursor)
	if err != nil {
		return models.Page[models.Comment]{}, err
	}

	var pinned, after, id any
	if from != nil {
		pinned, id = from.pinned, from.id.String()
		if tag == "recency" {
			after = fromMicros(from.key)
		} else {
			after = from.key
		}
	}

	keyType := "timestamptz"
	if tag == "relevance" {
		keyType = "bigint"
	}

	rows, err := s.db.QueryContext(ctx, selectComment+`
		where c.video_id = $2 and c.parent_id is null
			and (c.state = 'published' or (c.state = 'deleted' and c.reply_count > 0))
			and ($3::boolean is null
				or (c.pinned, `+key+`, c.id) < ($3::boolean, $4::`+keyType+`, $5::uuid))
		order by c.pinned desc, `+order+` desc, c.id desc
		limit $6`,
		viewerArg(q.Viewer), q.VideoID.String(), pinned, after, id, q.Limit+1,
	)
	if err != nil {
		return models.Page[models.Comment]{}, fmt.Errorf("list thread: %w", err)
	}

	return page(rows, q.Limit, func(c *models.Comment, score int64) string {
		k := score
		if tag == "recency" {
			k = micros(c.CreatedAt)
		}
		return encodeCursor(tag, position{pinned: c.Pinned, key: k, id: c.ID})
	})
}

// ListReplies implements models.Comments.
func (s *Store) ListReplies(
	ctx context.Context,
	parent uuid.UUID,
	cursor string,
	limit int,
	viewer *uuid.UUID,
) (models.Page[models.Comment], error) {
	from, err := decodeCursor("replies", cursor)
	if err != nil {
		return models.Page[models.Comment]{}, err
	}

	var after, id any
	if from != nil {
		after, id = fromMicros(from.key), from.id.String()
	}

	rows, err := s.db.QueryContext(ctx, selectComment+`
		where c.parent_id = $2 and c.state = 'published'
			and ($3::timestamptz is null or (c.created_at, c.id) > ($3::timestamptz, $4::uuid))
		order by c.created_at, c.id
		limit $5`,
		viewerArg(viewer), parent.String(), after, id, limit+1,
	)
	if err != nil {
		return models.Page[models.Comment]{}, fmt.Errorf("list replies: %w", err)
	}

	return page(rows, limit, func(c *models.Comment, _ int64) string {
		return encodeCursor("replies", position{key: micros(c.CreatedAt), id: c.ID})
	})
}

// page reads up to limit comments, and names the cursor after the last when
// there is more.
func page(
	rows *sql.Rows,
	limit int,
	cursor func(c *models.Comment, score int64) string,
) (models.Page[models.Comment], error) {
	defer func() { _ = rows.Close() }()

	out := models.Page[models.Comment]{Items: make([]models.Comment, 0, limit)}
	var scores []int64
	for rows.Next() {
		var score int64
		c, err := scanComment(rows, &score)
		if err != nil {
			return models.Page[models.Comment]{}, fmt.Errorf("scan comment: %w", err)
		}
		out.Items = append(out.Items, *c)
		scores = append(scores, score)
	}
	if err := rows.Err(); err != nil {
		return models.Page[models.Comment]{}, fmt.Errorf("read comments: %w", err)
	}

	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.Next = cursor(&out.Items[limit-1], scores[limit-1])
	}

	return out, nil
}

// Edit implements models.Comments.
func (s *Store) Edit(ctx context.Context, id uuid.UUID, text string) (*models.Comment, error) {
	res, err := s.db.ExecContext(ctx, `
		update comments.comments set text = $2, edited = true, updated_at = now()
		where id = $1 and state in ('published', 'held')`,
		id.String(), text,
	)
	if err != nil {
		return nil, fmt.Errorf("edit comment: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, models.ErrNotFound
	}

	return s.Get(ctx, id, nil)
}

// lock reads a comment for update.
func lock(ctx context.Context, tx *sql.Tx, id uuid.UUID) (*models.Comment, error) {
	c, err := scanComment(tx.QueryRowContext(ctx, selectComment+` where c.id = $2 for update of c`,
		nil, id.String()), nil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock comment: %w", err)
	}

	return c, nil
}

// closeModeration decides a comment's pending queue item, if it has one,
// recording how long it waited.
func closeModeration(ctx context.Context, tx *sql.Tx, id uuid.UUID, decision string) (bool, error) {
	var waited float64
	err := tx.QueryRowContext(ctx, `
		update comments.moderation_items set decided_at = now(), decision = $2
		where comment_id = $1 and decided_at is null
		returning extract(epoch from decided_at - queued_at)`,
		id.String(), decision,
	).Scan(&waited)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("decide moderation item: %w", err)
	}

	comments.ModerationLatency.Record(ctx, waited,
		metric.WithAttributes(attribute.String("decision", decision)))

	return true, nil
}

// Delete implements models.Comments. The row stays, in the deleted state and
// without its text, because its replies hang from it.
func (s *Store) Delete(ctx context.Context, id uuid.UUID) error {
	return pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if c.State != models.StatePublished && c.State != models.StateHeld {
			return models.ErrNotFound
		}

		if _, err := tx.ExecContext(ctx, `
			update comments.comments set state = 'deleted', text = '', pinned = false,
				updated_at = now()
			where id = $1`, id.String(),
		); err != nil {
			return fmt.Errorf("delete comment: %w", err)
		}

		if _, err := closeModeration(ctx, tx, id, "removed"); err != nil {
			return err
		}

		if c.State == models.StatePublished {
			return s.counted(ctx, tx, c, -1)
		}

		return nil
	})
}

// SetRating implements models.Comments, as engagement does for videos: the
// counters move by the difference, relative and under the comment's row
// lock, in the transaction that writes the rating.
func (s *Store) SetRating(
	ctx context.Context,
	id, user uuid.UUID,
	r models.Rating,
) (*models.Comment, error) {
	var out *models.Comment

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := refuseErased(ctx, tx, user); err != nil {
			return err
		}

		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if c.State != models.StatePublished {
			return models.ErrNotFound
		}

		// The comment's row lock serialises every rating of it, so the
		// previous rating read here is the one replaced.
		var prev string
		err = tx.QueryRowContext(ctx,
			`select rating from comments.comment_ratings where comment_id = $1 and user_id = $2`,
			id.String(), user.String(),
		).Scan(&prev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read comment rating: %w", err)
		}

		if models.Rating(prev) != r {
			if r == models.RatingNone {
				_, err = tx.ExecContext(ctx,
					`delete from comments.comment_ratings where comment_id = $1 and user_id = $2`,
					id.String(), user.String())
			} else {
				_, err = tx.ExecContext(ctx, `
					insert into comments.comment_ratings (comment_id, user_id, rating)
					values ($1, $2, $3)
					on conflict (comment_id, user_id) do update
						set rating = excluded.rating, updated_at = now()`,
					id.String(), user.String(), string(r))
			}
			if err != nil {
				return fmt.Errorf("write comment rating: %w", err)
			}

			likes, dislikes := delta(models.Rating(prev), r)
			if _, err := tx.ExecContext(ctx, `
				update comments.comments set likes = likes + $2, dislikes = dislikes + $3
				where id = $1`,
				id.String(), likes, dislikes,
			); err != nil {
				return fmt.Errorf("move comment counters: %w", err)
			}
		}

		out, err = get(ctx, tx, id, &user)
		return err
	})
	if err != nil {
		return nil, err
	}

	return out, nil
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

// SetPinned implements models.Comments. A video has at most one pinned
// comment, so pinning one unpins the last.
func (s *Store) SetPinned(ctx context.Context, id uuid.UUID, pinned bool) (*models.Comment, error) {
	var out *models.Comment

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		c, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if c.State != models.StatePublished {
			return models.ErrNotFound
		}
		if c.ParentID != nil {
			return models.ErrNotTopLevel
		}

		if pinned {
			if _, err := tx.ExecContext(ctx, `
				update comments.comments set pinned = false
				where video_id = $1 and parent_id is null and pinned and id <> $2`,
				c.VideoID.String(), id.String(),
			); err != nil {
				return fmt.Errorf("unpin previous: %w", err)
			}
		}

		if _, err := tx.ExecContext(ctx,
			`update comments.comments set pinned = $2 where id = $1`, id.String(), pinned,
		); err != nil {
			return fmt.Errorf("pin comment: %w", err)
		}

		out, err = get(ctx, tx, id, nil)
		return err
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// SetHearted implements models.Comments.
func (s *Store) SetHearted(
	ctx context.Context,
	id uuid.UUID,
	hearted bool,
) (*models.Comment, error) {
	res, err := s.db.ExecContext(ctx,
		`update comments.comments set hearted = $2 where id = $1 and state = 'published'`,
		id.String(), hearted,
	)
	if err != nil {
		return nil, fmt.Errorf("heart comment: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, models.ErrNotFound
	}

	return s.Get(ctx, id, nil)
}

// Counts implements models.Comments. A video video.visibility.changed made
// private reports zero, so a card for it shows no activity wherever it is
// still cached.
func (s *Store) Counts(ctx context.Context, videos []uuid.UUID) (map[uuid.UUID]int64, error) {
	out := make(map[uuid.UUID]int64, len(videos))
	if len(videos) == 0 {
		return out, nil
	}

	rows, err := s.db.QueryContext(ctx, `
		select v.id, case when coalesce(h.hidden, false) then 0 else coalesce(n.total, 0) end
		from unnest($1::uuid[]) as v (id)
		left join comments.video_counts n on n.video_id = v.id
		left join comments.videos h on h.video_id = v.id`,
		pg.UUIDs(videos),
	)
	if err != nil {
		return nil, fmt.Errorf("comment counts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			id uuid.UUID
			n  int64
		)
		if err := rows.Scan(pg.UUID(&id), &n); err != nil {
			return nil, fmt.Errorf("scan comment count: %w", err)
		}
		out[id] = n
	}

	return out, rows.Err()
}
