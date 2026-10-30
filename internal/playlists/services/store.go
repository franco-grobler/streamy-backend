package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// playlistColumns selects a playlist; queries alias playlist.playlists as p.
const playlistColumns = `p.id, p.owner_id, p.channel_id, p.kind, p.title, p.description,
	p.visibility, p.item_count, p.created_at, p.updated_at`

type scanner interface {
	Scan(dest ...any) error
}

func scanPlaylist(row scanner) (*models.Playlist, error) {
	var (
		p                models.Playlist
		kind, visibility string
	)

	if err := row.Scan(pg.UUID(&p.ID), pg.UUID(&p.OwnerID), pg.NullUUID(&p.ChannelID), &kind,
		&p.Title, &p.Description, &visibility, &p.ItemCount, &p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return nil, err
	}

	p.Kind = models.Kind(kind)
	p.Visibility = models.Visibility(visibility)
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()

	return &p, nil
}

// getPlaylist reads one playlist, locking its row when lock is set. The lock
// is what serialises every change to a playlist's items, so concurrent moves
// cannot both pick the same gap.
func getPlaylist(
	ctx context.Context,
	q pg.Querier,
	id uuid.UUID,
	lock bool,
) (*models.Playlist, error) {
	query := `select ` + playlistColumns + ` from playlist.playlists p where p.id = $1`
	if lock {
		query += ` for update`
	}

	p, err := scanPlaylist(q.QueryRowContext(ctx, query, id.String()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("playlists: read playlist: %w", err)
	}

	return p, nil
}

func queryPlaylists(
	ctx context.Context,
	q pg.Querier,
	query string,
	args ...any,
) ([]*models.Playlist, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("playlists: query playlists: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*models.Playlist
	for rows.Next() {
		p, err := scanPlaylist(rows)
		if err != nil {
			return nil, fmt.Errorf("playlists: scan playlist: %w", err)
		}
		out = append(out, p)
	}

	return out, rows.Err()
}

func insertPlaylist(ctx context.Context, tx *sql.Tx, p *models.Playlist) error {
	_, err := tx.ExecContext(ctx, `insert into playlist.playlists (id, owner_id, channel_id, kind,
		title, description, visibility, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $8)`,
		p.ID.String(), p.OwnerID.String(), pg.Nullable(p.ChannelID), string(p.Kind), p.Title,
		p.Description, string(p.Visibility), p.CreatedAt,
	)
	if err != nil {
		return fmt.Errorf("playlists: insert playlist: %w", err)
	}

	return nil
}

// systemPlaylist returns the owner's playlist of a system kind, creating it
// if it does not exist yet. The partial unique index makes two concurrent
// first uses agree on one row.
func (s *Service) systemPlaylist(
	ctx context.Context,
	tx *sql.Tx,
	owner uuid.UUID,
	kind models.Kind,
	lock bool,
) (*models.Playlist, error) {
	now := s.clock()
	if _, err := tx.ExecContext(ctx, `insert into playlist.playlists (id, owner_id, kind, title,
		visibility, created_at, updated_at)
		values ($1, $2, $3, $4, 'private', $5, $5)
		on conflict (owner_id, kind) where kind <> 'user' do nothing`,
		uuid.NewV7().String(), owner.String(), string(kind), kind.Title(), now,
	); err != nil {
		return nil, fmt.Errorf("playlists: create %s playlist: %w", kind, err)
	}

	query := `select ` + playlistColumns + ` from playlist.playlists p
		where p.owner_id = $1 and p.kind = $2`
	if lock {
		query += ` for update`
	}

	p, err := scanPlaylist(tx.QueryRowContext(ctx, query, owner.String(), string(kind)))
	if err != nil {
		return nil, fmt.Errorf("playlists: read %s playlist: %w", kind, err)
	}

	return p, nil
}

// touch records a change to a playlist's items: the count moves by delta and
// the playlist is updated now.
func (s *Service) touch(ctx context.Context, tx *sql.Tx, p *models.Playlist, delta int64) error {
	now := s.clock()
	if _, err := tx.ExecContext(ctx, `update playlist.playlists
		set item_count = item_count + $2, updated_at = $3 where id = $1`,
		p.ID.String(), delta, now,
	); err != nil {
		return fmt.Errorf("playlists: update item count: %w", err)
	}

	p.ItemCount += delta
	p.UpdatedAt = now

	return nil
}

// itemColumns selects an item and whether the projection knows its video to
// be unavailable. Queries alias playlist.items as i and join
// playlist.video_states as vs.
const itemColumns = `i.id, i.playlist_id, i.video_id, trim_scale(i.position)::text,
	coalesce(vs.state <> 'available', false), i.added_at, i.created_at, i.updated_at`

const itemFrom = ` from playlist.items i
	left join playlist.video_states vs on vs.video_id = i.video_id`

func scanItem(row scanner) (*models.Item, error) {
	var it models.Item
	if err := row.Scan(pg.UUID(&it.ID), pg.UUID(&it.PlaylistID), pg.UUID(&it.VideoID),
		&it.Position, &it.Unavailable, &it.AddedAt, &it.CreatedAt, &it.UpdatedAt,
	); err != nil {
		return nil, err
	}

	it.AddedAt = it.AddedAt.UTC()
	it.CreatedAt = it.CreatedAt.UTC()
	it.UpdatedAt = it.UpdatedAt.UTC()

	return &it, nil
}

func queryItems(
	ctx context.Context,
	q pg.Querier,
	where string,
	args ...any,
) ([]*models.Item, error) {
	rows, err := q.QueryContext(ctx, `select `+itemColumns+itemFrom+` where `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("playlists: query items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []*models.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("playlists: scan item: %w", err)
		}
		out = append(out, it)
	}

	return out, rows.Err()
}

// getItem reads one item of a playlist.
func getItem(ctx context.Context, q pg.Querier, playlist, id uuid.UUID) (*models.Item, error) {
	items, err := queryItems(ctx, q, `i.playlist_id = $1 and i.id = $2`,
		playlist.String(), id.String())
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, models.ErrNotFound
	}

	return items[0], nil
}

// findItem reads a playlist's item for a video, if it has one.
func findItem(ctx context.Context, q pg.Querier, playlist, video uuid.UUID) (*models.Item, error) {
	items, err := queryItems(ctx, q, `i.playlist_id = $1 and i.video_id = $2`,
		playlist.String(), video.String())
	if err != nil || len(items) == 0 {
		return nil, err
	}

	return items[0], nil
}

// edge is where an item goes when it is added: the end of the list, or the
// front.
type edge int

const (
	atEnd edge = iota
	atFront
)

// insertItem adds video to a playlist at one of its edges. The new position
// is one past the current extreme, so neither edge ever needs subdividing.
// It reports false, inserting nothing, when the video is already there.
func (s *Service) insertItem(
	ctx context.Context,
	tx *sql.Tx,
	p *models.Playlist,
	video uuid.UUID,
	at edge,
) (*models.Item, bool, error) {
	position := `coalesce((select max(position) from playlist.items where playlist_id = $2), 0) + 1`
	if at == atFront {
		position = `coalesce((select min(position) from playlist.items where playlist_id = $2), 1) - 1`
	}

	id := uuid.NewV7()
	now := s.clock()
	res, err := tx.ExecContext(ctx, `insert into playlist.items (id, playlist_id, video_id,
		position, added_at, created_at, updated_at)
		values ($1, $2, $3, `+position+`, $4, $4, $4)
		on conflict (playlist_id, video_id) do nothing`,
		id.String(), p.ID.String(), video.String(), now,
	)
	if err != nil {
		return nil, false, fmt.Errorf("playlists: insert item: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, false, err
	}

	if err := s.touch(ctx, tx, p, 1); err != nil {
		return nil, false, err
	}

	it, err := getItem(ctx, tx, p.ID, id)
	if err != nil {
		return nil, false, err
	}

	return it, true, nil
}

// deleteItems removes the items matching where from a playlist and adjusts
// its count, reporting how many went.
func (s *Service) deleteItems(
	ctx context.Context,
	tx *sql.Tx,
	p *models.Playlist,
	where string,
	arg string,
) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`delete from playlist.items where playlist_id = $1 and `+where, p.ID.String(), arg)
	if err != nil {
		return 0, fmt.Errorf("playlists: delete item: %w", err)
	}

	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}

	return n, s.touch(ctx, tx, p, -n)
}
