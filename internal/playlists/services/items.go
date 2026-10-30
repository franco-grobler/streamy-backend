package services

import (
	"context"
	"database/sql"
	"fmt"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// ListItems implements models.PlaylistService.
//
// The page is read in order, then checked against video in one IsVisibleTo
// call for the viewer: the projection kept from video's events is eventually
// consistent, and visibility is the one answer that must not come from a copy.
// The owner sees an item they may not watch marked unavailable, in its place;
// anyone else does not see it at all. When video cannot answer, the owner is
// served the projection's marks and anyone else no items, because guessing
// wrong would expose a private video.
func (s *Service) ListItems(
	ctx context.Context,
	p *models.Playlist,
	viewer *uuid.UUID,
	after *models.ItemCursor,
	limit int,
) (*models.ItemPage, error) {
	if limit <= 0 {
		limit = s.config.Pages.DefaultLimit
	}

	var position, id any
	if after != nil {
		position, id = after.Position, after.ID.String()
	}

	items, err := queryItems(ctx, s.db, `i.playlist_id = $1
		and ($2::numeric is null or (i.position, i.id) > ($2::numeric, $3::uuid))
		order by i.position, i.id limit $4`, p.ID.String(), position, id, limit+1)
	if err != nil {
		return nil, err
	}

	page := &models.ItemPage{}
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		page.Next = &models.ItemCursor{Position: last.Position, ID: last.ID}
	}

	calls := 0
	if len(items) > 0 {
		calls++
		items = s.hydrateItems(ctx, p, viewer, items)
	}
	s.recordCalls(ctx, "items", calls)

	page.Items = items

	return page, nil
}

// hydrateItems decides, for one viewer, which items are available and which
// are shown at all.
func (s *Service) hydrateItems(
	ctx context.Context,
	p *models.Playlist,
	viewer *uuid.UUID,
	items []*models.Item,
) []*models.Item {
	owner := viewer != nil && p.OwnedBy(*viewer)

	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.VideoID.String()
	}

	req := &videocontract.IsVisibleToRequest{VideoIds: ids}
	if viewer != nil {
		req.ViewerId = viewer.String()
	}

	res, err := s.video.IsVisibleTo(ctx, req)
	if err != nil {
		s.degrade(ctx, "video", "IsVisibleTo", err)
		if owner {
			return items
		}

		return []*models.Item{}
	}

	shown := make([]*models.Item, 0, len(items))
	for _, it := range items {
		it.Unavailable = !res.GetVisible()[it.VideoID.String()]
		if it.Unavailable && !owner {
			continue
		}
		shown = append(shown, it)
	}

	return shown
}

// checkVideo asks video whether the caller may watch a video they are about
// to save. Saving is a write, so an unanswered question fails it rather than
// letting an unwatchable video in.
func (s *Service) checkVideo(ctx context.Context, caller, video uuid.UUID) error {
	res, err := s.video.IsVisibleTo(ctx, &videocontract.IsVisibleToRequest{
		ViewerId: caller.String(),
		VideoIds: []string{video.String()},
	})
	if err != nil {
		s.logger.WarnContext(ctx, "video could not answer IsVisibleTo", "error", err)
		return models.ErrUnavailable
	}
	if !res.GetVisible()[video.String()] {
		return models.ErrNoVideo
	}

	return nil
}

func (s *Service) countAdded(ctx context.Context, kind models.Kind) {
	s.metrics.itemsAdded.Add(ctx, 1,
		metric.WithAttributes(attribute.String("streamy.playlists.kind", string(kind))))
}

// AddItem implements models.PlaylistService. Liked Videos is a projection of
// engagement's ratings and cannot be written to here.
func (s *Service) AddItem(ctx context.Context, id, caller, video uuid.UUID) (*models.Item, error) {
	// Ownership and kind are checked before the port call, so a caller who
	// may not write here learns that rather than whether the video exists;
	// they are checked again under the lock.
	p, err := getPlaylist(ctx, s.db, id, false)
	if err != nil {
		return nil, err
	}
	if err := writable(p, caller); err != nil {
		return nil, err
	}
	if err := s.checkVideo(ctx, caller, video); err != nil {
		return nil, err
	}

	var item *models.Item
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := owned(ctx, tx, id, caller)
		if err != nil {
			return err
		}
		if err := writable(p, caller); err != nil {
			return err
		}

		var added bool
		item, added, err = s.insertItem(ctx, tx, p, video, atEnd)
		if err != nil {
			return err
		}
		if !added {
			return models.Conflict("the video is already in this playlist")
		}
		s.countAdded(ctx, p.Kind)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return item, nil
}

// writable refuses a change to a playlist's items by anyone but its owner,
// and any direct change to Liked Videos.
func writable(p *models.Playlist, caller uuid.UUID) error {
	if !p.OwnedBy(caller) {
		return models.ErrForbidden
	}
	if p.Kind == models.KindLiked {
		return models.Conflict("liked videos follow your ratings; rate the video instead")
	}

	return nil
}

// MoveItem implements models.PlaylistService.
//
// The item gets a position between its new neighbours: one row update,
// whatever the length of the list. The playlist's row lock serialises moves,
// so two concurrent ones cannot pick the same gap. Only when the gap has been
// halved past the configured scale is the playlist renumbered first.
func (s *Service) MoveItem(
	ctx context.Context,
	id, caller, itemID uuid.UUID,
	after *uuid.UUID,
) (*models.Item, error) {
	start := time.Now()
	defer func() {
		s.metrics.reorder.Record(ctx, time.Since(start).Seconds())
	}()

	var item *models.Item
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := owned(ctx, tx, id, caller)
		if err != nil {
			return err
		}

		if item, err = getItem(ctx, tx, p.ID, itemID); err != nil {
			return err
		}
		if after != nil && *after == itemID {
			return nil
		}
		if after != nil {
			if _, err := getItem(ctx, tx, p.ID, *after); err != nil {
				return err
			}
		}

		position, err := s.positionFor(ctx, tx, p, itemID, after)
		if err != nil {
			return err
		}

		item.UpdatedAt = s.clock()
		if err := tx.QueryRowContext(ctx, `update playlist.items set position = $2::numeric,
			updated_at = $3 where id = $1 returning trim_scale(position)::text`,
			itemID.String(), position, item.UpdatedAt,
		).Scan(&item.Position); err != nil {
			return fmt.Errorf("playlists: move item: %w", err)
		}

		return s.touch(ctx, tx, p, 0)
	})
	if err != nil {
		return nil, err
	}

	return item, nil
}

// positionFor computes the position that puts an item after another, or at
// the front, renumbering the playlist first if that position would carry
// more fractional digits than configured.
func (s *Service) positionFor(
	ctx context.Context,
	tx *sql.Tx,
	p *models.Playlist,
	item uuid.UUID,
	after *uuid.UUID,
) (string, error) {
	var afterID any
	if after != nil {
		afterID = after.String()
	}

	// Between the item it follows (or nothing, at the front) and the next
	// one along, the moving item itself excepted. Halving the sum is exact
	// on numeric: the result's scale is one more than its inputs'.
	query := `with a as (
			select position from playlist.items where id = $3::uuid
		), b as (
			select min(position) as position from playlist.items
			where playlist_id = $1 and id <> $2
				and ($3::uuid is null or position > (select position from a))
		)
		select trim_scale(case
			when $3::uuid is null and b.position is null then 0
			when $3::uuid is null then b.position - 1
			when b.position is null then (select position from a) + 1
			else ((select position from a) + b.position) * 0.5
		end)::text, scale(trim_scale(case
			when $3::uuid is null or b.position is null then 0
			else ((select position from a) + b.position) * 0.5
		end))
		from b`

	for attempt := 0; ; attempt++ {
		var (
			position string
			scale    int
		)
		if err := tx.QueryRowContext(ctx, query, p.ID.String(), item.String(), afterID).
			Scan(&position, &scale); err != nil {
			return "", fmt.Errorf("playlists: compute position: %w", err)
		}
		if scale <= s.config.Ordering.MaxScale || attempt > 0 {
			return position, nil
		}

		if err := s.rebalance(ctx, tx, p); err != nil {
			return "", err
		}
	}
}

// rebalance renumbers a playlist's items to whole numbers in their current
// order, restoring room between every pair. It is the one operation whose
// cost grows with the list, which is why streamy.playlists.rebalances counts
// it.
func (s *Service) rebalance(ctx context.Context, tx *sql.Tx, p *models.Playlist) error {
	if _, err := tx.ExecContext(ctx, `update playlist.items i set position = r.n
		from (
			select id, row_number() over (order by position, id) as n
			from playlist.items where playlist_id = $1
		) r
		where i.id = r.id`, p.ID.String()); err != nil {
		return fmt.Errorf("playlists: rebalance: %w", err)
	}

	s.metrics.rebalances.Add(ctx, 1)
	s.logger.InfoContext(ctx, "rebalanced a playlist", "playlist_id", p.ID.String())

	return nil
}

// RemoveItem implements models.PlaylistService.
func (s *Service) RemoveItem(ctx context.Context, id, caller, item uuid.UUID) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := owned(ctx, tx, id, caller)
		if err != nil {
			return err
		}
		if err := writable(p, caller); err != nil {
			return err
		}

		n, err := s.deleteItems(ctx, tx, p, `id = $2`, item.String())
		if err != nil {
			return err
		}
		if n == 0 {
			return models.ErrNotFound
		}

		return nil
	})
}

// SaveForLater implements models.PlaylistService. Saving a video already
// there returns the item it already has, in its place.
func (s *Service) SaveForLater(ctx context.Context, owner, video uuid.UUID) (*models.Item, error) {
	if err := s.checkVideo(ctx, owner, video); err != nil {
		return nil, err
	}

	var item *models.Item
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := s.systemPlaylist(ctx, tx, owner, models.KindWatchLater, true)
		if err != nil {
			return err
		}

		if item, err = findItem(ctx, tx, p.ID, video); err != nil || item != nil {
			return err
		}

		if item, _, err = s.insertItem(ctx, tx, p, video, atEnd); err != nil {
			return err
		}
		s.countAdded(ctx, p.Kind)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return item, nil
}

// RemoveFromWatchLater implements models.PlaylistService. Removing a video
// that is not there succeeds.
func (s *Service) RemoveFromWatchLater(ctx context.Context, owner, video uuid.UUID) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := s.systemPlaylist(ctx, tx, owner, models.KindWatchLater, true)
		if err != nil {
			return err
		}

		_, err = s.deleteItems(ctx, tx, p, `video_id = $2`, video.String())

		return err
	})
}
