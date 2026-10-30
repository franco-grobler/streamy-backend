package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"uuid"

	"github.com/lib/pq"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/comments"
	"github.com/franco-grobler/streamy-backend/internal/comments/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// GetSettings implements models.Moderation.
func (s *Store) GetSettings(ctx context.Context, channel uuid.UUID) (*models.Settings, error) {
	return getSettings(ctx, s.db, channel)
}

func getSettings(ctx context.Context, q pg.Querier, channel uuid.UUID) (*models.Settings, error) {
	out := &models.Settings{
		ChannelID:         channel,
		Policy:            models.PolicyOpen,
		BlockedWords:      []string{},
		BlockedChannelIDs: []uuid.UUID{},
	}

	var policy string
	err := q.QueryRowContext(ctx,
		`select policy, hold_suspected from comments.channel_settings where channel_id = $1`,
		channel.String(),
	).Scan(&policy, &out.HoldSuspected)
	switch {
	case err == nil:
		out.Policy = models.Policy(policy)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("read settings: %w", err)
	}

	if err := q.QueryRowContext(ctx, `
		select
			coalesce((select array_agg(word order by word) from comments.blocked_words
				where channel_id = $1), '{}'),
			coalesce((select array_agg(blocked_channel_id order by blocked_channel_id)
				from comments.blocked_channels where channel_id = $1), '{}')`,
		channel.String(),
	).Scan((*pq.StringArray)(&out.BlockedWords), pg.UUIDArray(&out.BlockedChannelIDs)); err != nil {
		return nil, fmt.Errorf("read blocks: %w", err)
	}

	return out, nil
}

// ReplaceSettings implements models.Moderation. The settings are replaced
// whole, blocked channels included — those a rejection blocked too.
func (s *Store) ReplaceSettings(
	ctx context.Context,
	set models.Settings,
) (*models.Settings, error) {
	words := make([]string, 0, len(set.BlockedWords))
	for _, w := range set.BlockedWords {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" && !slices.Contains(words, w) {
			words = append(words, w)
		}
	}

	var out *models.Settings
	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		channel := set.ChannelID.String()

		for _, q := range []struct {
			sql  string
			args []any
		}{
			{
				`insert into comments.channel_settings (channel_id, policy, hold_suspected)
				values ($1, $2, $3)
				on conflict (channel_id) do update set policy = excluded.policy,
					hold_suspected = excluded.hold_suspected, updated_at = now()`,
				[]any{channel, string(set.Policy), set.HoldSuspected},
			},
			{`delete from comments.blocked_words where channel_id = $1`, []any{channel}},
			{`insert into comments.blocked_words (channel_id, word)
				select $1, unnest($2::text[])`, []any{channel, pq.StringArray(words)}},
			{`delete from comments.blocked_channels where channel_id = $1`, []any{channel}},
			{
				`insert into comments.blocked_channels (channel_id, blocked_channel_id)
				select distinct $1::uuid, unnest($2::uuid[])`,
				[]any{channel, pg.UUIDs(set.BlockedChannelIDs)},
			},
		} {
			if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
				return fmt.Errorf("replace settings: %w", err)
			}
		}

		var err error
		out, err = getSettings(ctx, tx, set.ChannelID)
		return err
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// Report implements models.Moderation. A reporter counts once per comment,
// and a published comment enters its creator's queue on its first pending
// report; a held one is already there.
func (s *Store) Report(ctx context.Context, r models.Report) error {
	added := false

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := refuseErased(ctx, tx, r.ReporterID); err != nil {
			return err
		}

		c, err := lock(ctx, tx, r.CommentID)
		if err != nil {
			return err
		}
		if c.State != models.StatePublished && c.State != models.StateHeld {
			return models.ErrNotFound
		}

		res, err := tx.ExecContext(ctx, `
			insert into comments.reports (comment_id, reporter_id, reason, detail)
			values ($1, $2, $3, $4) on conflict do nothing`,
			r.CommentID.String(), r.ReporterID.String(), r.Reason, r.Detail,
		)
		if err != nil {
			return fmt.Errorf("insert report: %w", err)
		}
		n, _ := res.RowsAffected()
		added = n == 1

		if c.State != models.StatePublished {
			return nil
		}

		return s.enqueueModeration(ctx, tx, c, models.ReasonReported)
	})
	if err != nil {
		return err
	}

	if added {
		comments.Reports.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", r.Reason)))
	}

	return nil
}

// Queue implements models.Moderation.
func (s *Store) Queue(
	ctx context.Context,
	channel uuid.UUID,
	reason *models.Reason,
	cursor string,
	limit int,
) (models.Page[models.ModerationItem], error) {
	from, err := decodeCursor("queue", cursor)
	if err != nil {
		return models.Page[models.ModerationItem]{}, err
	}

	var after, id, only any
	if from != nil {
		after, id = fromMicros(from.key), from.id.String()
	}
	if reason != nil {
		only = string(*reason)
	}

	rows, err := s.db.QueryContext(ctx, `select `+commentColumns+`,
			m.id, m.reason, m.queued_at, rep.n, rep.reasons`+commentFrom+`
		join comments.moderation_items m on m.comment_id = c.id
		cross join lateral (
			select count(*)::int as n,
				coalesce(array_agg(distinct reason order by reason), '{}') as reasons
			from comments.reports where comment_id = c.id
		) rep
		where m.channel_id = $2 and m.decided_at is null
			and ($3::text is null or m.reason = $3::text)
			and ($4::timestamptz is null or (m.queued_at, m.id) > ($4::timestamptz, $5::uuid))
		order by m.queued_at, m.id
		limit $6`,
		nil, channel.String(), only, after, id, limit+1,
	)
	if err != nil {
		return models.Page[models.ModerationItem]{}, fmt.Errorf("moderation queue: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := models.Page[models.ModerationItem]{Items: make([]models.ModerationItem, 0, limit)}
	for rows.Next() {
		var (
			item   models.ModerationItem
			reason string
		)
		c, err := scanComment(rows, nil,
			pg.UUID(&item.ID), &reason, &item.QueuedAt, &item.ReportCount,
			(*pq.StringArray)(&item.ReportReasons))
		if err != nil {
			return models.Page[models.ModerationItem]{}, fmt.Errorf("scan moderation item: %w", err)
		}
		item.Comment, item.Reason = *c, models.Reason(reason)
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return models.Page[models.ModerationItem]{}, fmt.Errorf("moderation queue: %w", err)
	}

	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		last := out.Items[limit-1]
		out.Next = encodeCursor("queue", position{key: micros(last.QueuedAt), id: last.ID})
	}

	return out, nil
}

// decideQueued locks a comment's pending queue item and decides it, telling a
// comment that was never queued from one already decided.
func decideQueued(
	ctx context.Context,
	tx *sql.Tx,
	id uuid.UUID,
	decision string,
) (*models.Comment, error) {
	c, err := lock(ctx, tx, id)
	if err != nil {
		return nil, err
	}

	decided, err := closeModeration(ctx, tx, id, decision)
	if err != nil {
		return nil, err
	}
	if decided {
		return c, nil
	}

	var ever bool
	if err := tx.QueryRowContext(
		ctx,
		`select exists (select 1 from comments.moderation_items where comment_id = $1)`,
		id.String(),
	).Scan(&ever); err != nil {
		return nil, fmt.Errorf("check moderation history: %w", err)
	}
	if ever {
		return nil, models.ErrAlreadyDecided
	}

	return nil, models.ErrNotFound
}

// Approve implements models.Moderation. This is where a held comment is
// published, and so where comment.created is announced for it.
func (s *Store) Approve(ctx context.Context, id uuid.UUID) (*models.Comment, error) {
	var out *models.Comment

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		c, err := decideQueued(ctx, tx, id, "approved")
		if err != nil {
			return err
		}

		if c.State == models.StateHeld {
			if _, err := tx.ExecContext(ctx, `
				update comments.comments set state = 'published', updated_at = now()
				where id = $1`, id.String(),
			); err != nil {
				return fmt.Errorf("publish comment: %w", err)
			}
			if err := s.counted(ctx, tx, c, 1); err != nil {
				return err
			}
		}

		out, err = get(ctx, tx, id, nil)
		return err
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// Reject implements models.Moderation. A reported comment that was published
// is removed from the platform's view, so comment.deleted is announced for
// it; a held one never appeared, so nothing is.
func (s *Store) Reject(
	ctx context.Context,
	id uuid.UUID,
	blockAuthor bool,
) (*models.Comment, error) {
	var out *models.Comment

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		c, err := decideQueued(ctx, tx, id, "rejected")
		if err != nil {
			return err
		}

		if c.State == models.StatePublished || c.State == models.StateHeld {
			if _, err := tx.ExecContext(ctx, `
				update comments.comments set state = 'rejected', pinned = false, updated_at = now()
				where id = $1`, id.String(),
			); err != nil {
				return fmt.Errorf("reject comment: %w", err)
			}
			if c.State == models.StatePublished {
				if err := s.counted(ctx, tx, c, -1); err != nil {
					return err
				}
			}
		}

		if blockAuthor {
			if _, err := tx.ExecContext(ctx, `
				insert into comments.blocked_channels (channel_id, blocked_channel_id)
				values ($1, $2) on conflict do nothing`,
				c.VideoChannelID.String(), c.AuthorChannelID.String(),
			); err != nil {
				return fmt.Errorf("block author: %w", err)
			}
		}

		out, err = get(ctx, tx, id, nil)
		return err
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// QueueDepth is the number of comments awaiting a decision, across every
// channel.
func (s *Store) QueueDepth(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.QueryRowContext(ctx,
		`select count(*) from comments.moderation_items where decided_at is null`,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("queue depth: %w", err)
	}

	return n, nil
}
