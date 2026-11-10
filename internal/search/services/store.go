package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Table names. A rebuild writes into rebuildTable and swaps it in.
const (
	liveTable    = "search.documents"
	rebuildTable = "search.documents_rebuild"
)

// documentColumns are the written columns of a document, in the order
// upsertDocument binds them.
const documentColumns = `entity_id, type, title, description, keywords, channel_id, owner_id,
	published_at, duration_seconds, has_captions, max_resolution, views, likes, indexed_at,
	age_restricted`

func nullInt(v *int32) any {
	if v == nil {
		return nil
	}

	return *v
}

func nullBool(v *bool) any {
	if v == nil {
		return nil
	}

	return *v
}

// upsertDocument writes a document into table, replacing any the live table
// holds for the same entity. The rebuild table has no unique index while it
// is loaded, and each entity is written to it once, so it takes a plain
// insert.
func upsertDocument(ctx context.Context, q pg.Querier, table string, d *models.Document) error {
	conflict := ``
	if table == liveTable {
		conflict = ` on conflict (entity_id) do update set type = excluded.type,
			title = excluded.title, description = excluded.description,
			keywords = excluded.keywords, channel_id = excluded.channel_id,
			owner_id = excluded.owner_id, published_at = excluded.published_at,
			duration_seconds = excluded.duration_seconds, has_captions = excluded.has_captions,
			max_resolution = excluded.max_resolution, views = excluded.views,
			likes = excluded.likes, indexed_at = excluded.indexed_at,
			age_restricted = excluded.age_restricted`
	}

	_, err := q.ExecContext(ctx, `insert into `+table+` (`+documentColumns+`)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`+conflict,
		d.EntityID.String(), string(d.Type), d.Title, d.Description, d.Keywords,
		pg.Nullable(d.ChannelID), pg.Nullable(d.OwnerID), d.PublishedAt,
		nullInt(d.DurationSeconds), nullBool(d.HasCaptions), nullInt(d.MaxResolution),
		d.Views, d.Likes, d.IndexedAt, d.AgeRestricted,
	)
	if err != nil {
		return fmt.Errorf("search: index document: %w", err)
	}

	return nil
}

// removeDocument deletes an entity's document from the live index.
func removeDocument(ctx context.Context, q pg.Querier, id uuid.UUID) error {
	if _, err := q.ExecContext(ctx,
		`delete from search.documents where entity_id = $1`, id.String()); err != nil {
		return fmt.Errorf("search: remove document: %w", err)
	}

	return nil
}

// GetDocument implements models.SearchService.
func (s *Service) GetDocument(ctx context.Context, id uuid.UUID) (*models.Document, error) {
	var (
		d                    models.Document
		typ                  string
		duration, resolution sql.NullInt32
		captions             sql.NullBool
		eventAt, appliedAt   sql.NullTime
		removed, deleted     sql.NullBool
		st                   models.IndexState
	)

	err := s.db.QueryRowContext(ctx, `select d.entity_id, d.type, d.title, d.description,
		d.keywords, d.channel_id, d.owner_id, d.published_at, d.duration_seconds, d.has_captions,
		d.max_resolution, d.views, d.likes, d.indexed_at, d.document::text, d.age_restricted,
		st.last_event_id, st.last_event_at, st.applied_at, st.removed, st.deleted
		from search.documents d
		left join search.index_state st on st.entity_id = d.entity_id
		where d.entity_id = $1`, id.String()).Scan(
		pg.UUID(&d.EntityID), &typ, &d.Title, &d.Description, &d.Keywords,
		pg.NullUUID(&d.ChannelID), pg.NullUUID(&d.OwnerID), &d.PublishedAt, &duration, &captions,
		&resolution, &d.Views, &d.Likes, &d.IndexedAt, &d.Text, &d.AgeRestricted,
		pg.NullUUID(&st.LastEventID), &eventAt, &appliedAt, &removed, &deleted,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("search: read document: %w", err)
	}

	d.Type = models.EntityType(typ)
	d.PublishedAt = d.PublishedAt.UTC()
	d.IndexedAt = d.IndexedAt.UTC()
	if duration.Valid {
		d.DurationSeconds = &duration.Int32
	}
	if resolution.Valid {
		d.MaxResolution = &resolution.Int32
	}
	if captions.Valid {
		d.HasCaptions = &captions.Bool
	}
	if eventAt.Valid {
		st.LastEventAt = eventAt.Time.UTC()
		st.AppliedAt = appliedAt.Time.UTC()
		st.Removed = removed.Bool
		st.Deleted = deleted.Bool
		d.State = &st
	}

	return &d, nil
}

// lockState reads an entity's index state for update, creating it first so
// that two events about a new entity serialise on one row. A new entity's
// state is older than any event.
func lockState(
	ctx context.Context,
	tx *sql.Tx,
	id uuid.UUID,
	typ models.EntityType,
	now time.Time,
) (*models.IndexState, error) {
	if _, err := tx.ExecContext(ctx, `insert into search.index_state (entity_id, type,
		last_event_at, applied_at) values ($1, $2, '0001-01-01T00:00:00Z', $3)
		on conflict (entity_id) do nothing`, id.String(), string(typ), now); err != nil {
		return nil, fmt.Errorf("search: create index state: %w", err)
	}

	var st models.IndexState
	if err := tx.QueryRowContext(ctx, `select last_event_id, last_event_at, applied_at, removed,
		deleted from search.index_state where entity_id = $1 for update`, id.String()).Scan(
		pg.NullUUID(&st.LastEventID), &st.LastEventAt, &st.AppliedAt, &st.Removed, &st.Deleted,
	); err != nil {
		return nil, fmt.Errorf("search: read index state: %w", err)
	}

	return &st, nil
}

// saveState records the event just applied to an entity.
func saveState(
	ctx context.Context,
	tx *sql.Tx,
	id, event uuid.UUID,
	at, now time.Time,
	removed, deleted bool,
) error {
	if _, err := tx.ExecContext(ctx, `update search.index_state set last_event_id = $2,
		last_event_at = greatest(last_event_at, $3), applied_at = $4, removed = $5,
		deleted = deleted or $6 where entity_id = $1`,
		id.String(), event.String(), at, now, removed, deleted); err != nil {
		return fmt.Errorf("search: record index state: %w", err)
	}

	return nil
}
