package services

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/feed/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Cache is FeedCache in Postgres.
type Cache struct {
	db *sql.DB
}

// NewCache returns the cache over db.
func NewCache(db *sql.DB) *Cache { return &Cache{db: db} }

// Key identifies one page of one feed for one viewer.
func Key(r Request) string {
	parts := []string{string(r.Surface), "anon", r.Region, "", "", r.Cursor, strconv.Itoa(r.Limit)}
	if r.Viewer != nil {
		parts[1] = r.Viewer.String()
	}
	if r.Category != nil {
		parts[3] = r.Category.String()
	}
	if r.Seed != nil {
		parts[4] = r.Seed.String()
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))

	return hex.EncodeToString(sum[:])
}

// Get returns the page under key if it was written within maxAge of now.
func (c *Cache) Get(
	ctx context.Context,
	key string,
	maxAge time.Duration,
	now time.Time,
) (*models.Page, error) {
	var raw []byte
	err := c.db.QueryRowContext(ctx, `select page from feed.pages where key = $1 and created_at > $2`,
		key, now.Add(-maxAge)).
		Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read cached page: %w", err)
	}
	var page models.Page
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, fmt.Errorf("decode cached page: %w", err)
	}

	return &page, nil
}

// Put writes a page under key.
func (c *Cache) Put(
	ctx context.Context,
	key string,
	r Request,
	page *models.Page,
	now time.Time,
) error {
	raw, err := json.Marshal(page)
	if err != nil {
		return fmt.Errorf("encode page: %w", err)
	}
	_, err = c.db.ExecContext(ctx, `insert into feed.pages (key, surface, viewer_id, video_ids,
			channel_ids, page, created_at) values ($1, $2, $3, $4, $5, $6, $7)
		on conflict (key) do update set video_ids = excluded.video_ids,
			channel_ids = excluded.channel_ids, page = excluded.page, created_at = excluded.created_at`,
		key, string(r.Surface), pg.Nullable(r.Viewer), pg.UUIDs(page.VideoIDs()),
		pg.UUIDs(page.ChannelIDs()), pg.JSON(raw), now)
	if err != nil {
		return fmt.Errorf("write cached page: %w", err)
	}

	return nil
}

// Querier runs a statement inside or outside a transaction.
type Querier = pg.Querier

// InvalidateVideo drops every page holding the video.
func (c *Cache) InvalidateVideo(ctx context.Context, q Querier, video uuid.UUID) error {
	_, err := q.ExecContext(
		ctx,
		`delete from feed.pages where video_ids @> array[$1::uuid]`,
		video.String(),
	)
	if err != nil {
		return fmt.Errorf("invalidate video pages: %w", err)
	}

	return nil
}

// InvalidateChannel drops every page showing the channel, so its display
// data is fetched afresh.
func (c *Cache) InvalidateChannel(ctx context.Context, q Querier, channel uuid.UUID) error {
	_, err := q.ExecContext(ctx, `delete from feed.pages where channel_ids @> array[$1::uuid]`,
		channel.String())
	if err != nil {
		return fmt.Errorf("invalidate channel pages: %w", err)
	}

	return nil
}

// InvalidateViewer drops a viewer's pages.
func (c *Cache) InvalidateViewer(ctx context.Context, q Querier, viewer uuid.UUID) error {
	_, err := q.ExecContext(ctx, `delete from feed.pages where viewer_id = $1`, viewer.String())
	if err != nil {
		return fmt.Errorf("invalidate viewer pages: %w", err)
	}

	return nil
}

// DB is the cache's own connection, for invalidations outside an event.
func (c *Cache) DB() Querier { return c.db }

// Sweep deletes pages written before cutoff.
func (c *Cache) Sweep(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := c.db.ExecContext(ctx, `delete from feed.pages where created_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("sweep pages: %w", err)
	}

	return res.RowsAffected()
}
