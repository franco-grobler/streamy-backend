package services

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	"github.com/franco-grobler/streamy-backend/internal/recommendations/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Store is the recommendation schema in Postgres: the projections the
// events build, the queries the ranking reads, and the offline rebuilds.
type Store struct {
	db     *sql.DB
	config recommendations.Config
}

var (
	_ models.RankingReader = (*Store)(nil)
	_ models.ProfileStore  = (*Store)(nil)
	_ models.JobStore      = (*Store)(nil)
)

// NewStore returns the store over db.
func NewStore(db *sql.DB, config recommendations.Config) *Store {
	return &Store{db: db, config: config}
}

// nilUUID keys the all-category trending snapshot.
var nilUUID = uuid.Nil()

// decayed is the SQL for a weight stored at ref_at, decayed to $now. The
// half-life is in seconds.
func decayed(weight, refAt, now, halfLife string) string {
	return weight + ` * power(0.5, extract(epoch from (` + now + `::timestamptz - ` + refAt +
		`)) / ` + halfLife + `)`
}

const itemColumns = `i.video_id, i.channel_id, i.category_id, i.duration_seconds,
	i.published_at, i.views, i.likes, i.dislikes, i.velocity`

func scanItem(row interface{ Scan(...any) error }, extra ...any) (models.Item, error) {
	var it models.Item
	dest := append([]any{
		pg.UUID(&it.VideoID), pg.NullUUID(&it.ChannelID), pg.NullUUID(&it.CategoryID),
		&it.DurationSeconds, &it.PublishedAt, &it.Views, &it.Likes, &it.Dislikes, &it.Velocity,
	}, extra...)

	return it, row.Scan(dest...)
}

func (s *Store) items(ctx context.Context, query string, args ...any) ([]models.Item, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []models.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}

	return out, rows.Err()
}

// Signals implements models.RankingReader.
func (s *Store) Signals(
	ctx context.Context,
	viewers []uuid.UUID,
	now time.Time,
) (map[uuid.UUID]*models.Signals, error) {
	out := make(map[uuid.UUID]*models.Signals, len(viewers))
	for _, v := range viewers {
		out[v] = &models.Signals{ViewerID: v}
	}
	if len(viewers) == 0 {
		return out, nil
	}

	rows, err := s.db.QueryContext(ctx, `select viewer_id, kind, target_id, `+
		decayed("weight", "ref_at", "$2", "$3")+`, last_seen_at
		from recommendation.affinities where viewer_id = any($1::uuid[])`,
		pg.UUIDs(viewers), now, s.config.Signals.HalfLife.Seconds())
	if err != nil {
		return nil, fmt.Errorf("read affinities: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			viewer, target uuid.UUID
			kind           string
			a              models.Affinity
		)
		if err := rows.Scan(pg.UUID(&viewer), &kind, pg.UUID(&target), &a.Weight,
			&a.LastSeenAt); err != nil {
			return nil, fmt.Errorf("scan affinity: %w", err)
		}
		if a.Weight <= 0 {
			// A net-negative interest is remembered but not reported.
			continue
		}
		a.ID = target
		sig := out[viewer]
		if kind == "category" {
			sig.Categories = append(sig.Categories, a)
		} else {
			sig.Channels = append(sig.Channels, a)
		}
		if sig.UpdatedAt == nil || a.LastSeenAt.After(*sig.UpdatedAt) {
			at := a.LastSeenAt
			sig.UpdatedAt = &at
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read affinities: %w", err)
	}

	regions, err := s.db.QueryContext(ctx, `select viewer_id, coalesce(region, '')
		from recommendation.viewers where viewer_id = any($1::uuid[])`, pg.UUIDs(viewers))
	if err != nil {
		return nil, fmt.Errorf("read viewers: %w", err)
	}
	defer func() { _ = regions.Close() }()
	for regions.Next() {
		var (
			viewer uuid.UUID
			region string
		)
		if err := regions.Scan(pg.UUID(&viewer), &region); err != nil {
			return nil, fmt.Errorf("scan viewer: %w", err)
		}
		out[viewer].Region = region
	}

	for _, sig := range out {
		sig.Categories = normalise(sig.Categories)
		sig.Channels = normalise(sig.Channels)
	}

	return out, regions.Err()
}

// normalise scales weights against the strongest and orders them strongest
// first, ties by id, so the model reads the same however it was stored.
func normalise(list []models.Affinity) []models.Affinity {
	if len(list) == 0 {
		return nil
	}
	top := 0.0
	for _, a := range list {
		top = max(top, a.Weight)
	}
	for i := range list {
		list[i].Weight /= top
	}
	slices.SortFunc(list, func(a, b models.Affinity) int {
		if c := cmp.Compare(b.Weight, a.Weight); c != 0 {
			return c
		}

		return compareIDs(a.ID, b.ID)
	})

	return list
}

// Item implements models.RankingReader.
func (s *Store) Item(ctx context.Context, id uuid.UUID) (*models.Item, error) {
	it, err := scanItem(s.db.QueryRowContext(ctx, `select `+itemColumns+`
		from recommendation.items i where i.video_id = $1 and i.in_pool`, id.String()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read item: %w", err)
	}

	return &it, nil
}

// SubscriptionCandidates implements models.RankingReader.
func (s *Store) SubscriptionCandidates(
	ctx context.Context, viewer uuid.UUID, since time.Time, limit int,
) ([]models.Item, error) {
	out, err := s.items(ctx, `select `+itemColumns+`
		from recommendation.subscriptions sub
		join recommendation.items i on i.channel_id = sub.channel_id and i.in_pool
		where sub.viewer_id = $1 and sub.active and i.published_at > $2
		order by i.published_at desc, i.video_id desc limit $3`, viewer.String(), since, limit)
	if err != nil {
		return nil, fmt.Errorf("subscription candidates: %w", err)
	}

	return out, nil
}

// TrendingCandidates implements models.RankingReader.
func (s *Store) TrendingCandidates(
	ctx context.Context, region string, category *uuid.UUID, limit int,
) ([]models.Candidate, bool, error) {
	cat := nilUUID
	if category != nil {
		cat = *category
	}

	var found bool
	if err := s.db.QueryRowContext(ctx, `select exists (select 1
		from recommendation.trending_snapshots where region = $1 and category_id = $2)`,
		region, cat.String()).Scan(&found); err != nil {
		return nil, false, fmt.Errorf("trending snapshot: %w", err)
	}
	if !found {
		return nil, false, nil
	}

	rows, err := s.db.QueryContext(ctx, `select `+itemColumns+`, t.score
		from recommendation.trending t
		join recommendation.items i on i.video_id = t.video_id and i.in_pool
		where t.region = $1 and t.category_id = $2 order by t.rank limit $3`,
		region, cat.String(), limit)
	if err != nil {
		return nil, false, fmt.Errorf("trending candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.Candidate
	for rows.Next() {
		var score float64
		it, err := scanItem(rows, &score)
		if err != nil {
			return nil, false, fmt.Errorf("scan trending candidate: %w", err)
		}
		out = append(out, models.Candidate{
			Item: it, Sources: []models.Source{models.SourceTrending}, TrendingScore: score,
		})
	}

	return out, true, rows.Err()
}

// AffinityCandidates implements models.RankingReader.
func (s *Store) AffinityCandidates(
	ctx context.Context, categories, channels []uuid.UUID, since time.Time, limit int,
) ([]models.Item, error) {
	if len(categories) == 0 && len(channels) == 0 {
		return nil, nil
	}
	out, err := s.items(ctx, `select `+itemColumns+` from recommendation.items i
		where i.in_pool and i.published_at > $3
			and (i.category_id = any($1::uuid[]) or i.channel_id = any($2::uuid[]))
		order by i.published_at desc, i.video_id desc limit $4`,
		pg.UUIDs(categories), pg.UUIDs(channels), since, limit)
	if err != nil {
		return nil, fmt.Errorf("affinity candidates: %w", err)
	}

	return out, nil
}

// FreshCandidates implements models.RankingReader.
func (s *Store) FreshCandidates(
	ctx context.Context, category *uuid.UUID, since time.Time, limit int,
) ([]models.Item, error) {
	out, err := s.items(ctx, `select `+itemColumns+` from recommendation.items i
		where i.in_pool and i.published_at > $1 and ($2::uuid is null or i.category_id = $2)
		order by i.published_at desc, i.video_id desc limit $3`,
		since, pg.Nullable(category), limit)
	if err != nil {
		return nil, fmt.Errorf("fresh candidates: %w", err)
	}

	return out, nil
}

// CovisitedCandidates implements models.RankingReader.
func (s *Store) CovisitedCandidates(
	ctx context.Context, seed uuid.UUID, limit int,
) ([]models.Candidate, error) {
	rows, err := s.db.QueryContext(ctx, `select `+itemColumns+`, c.strength
		from recommendation.covisitation c
		join recommendation.items i on i.video_id = c.related_id and i.in_pool
		where c.video_id = $1 order by c.strength desc, c.related_id desc limit $2`,
		seed.String(), limit)
	if err != nil {
		return nil, fmt.Errorf("covisited candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.Candidate
	for rows.Next() {
		var strength float64
		it, err := scanItem(rows, &strength)
		if err != nil {
			return nil, fmt.Errorf("scan covisited candidate: %w", err)
		}
		out = append(out, models.Candidate{
			Item: it, Sources: []models.Source{models.SourceCovisitation}, Covisitation: strength,
		})
	}

	return out, rows.Err()
}

// Filter implements models.RankingReader.
func (s *Store) Filter(
	ctx context.Context, viewer uuid.UUID, ids []uuid.UUID, watchedSince *time.Time,
) (models.Filter, error) {
	f := models.Filter{
		SuppressedVideos:   map[uuid.UUID]bool{},
		SuppressedChannels: map[uuid.UUID]bool{},
		Watched:            map[uuid.UUID]bool{},
	}

	rows, err := s.db.QueryContext(ctx, `select kind, target_id from recommendation.suppressions
		where viewer_id = $1 and (kind = 'channel' or target_id = any($2::uuid[]))`,
		viewer.String(), pg.UUIDs(ids))
	if err != nil {
		return f, fmt.Errorf("read suppressions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			kind   string
			target uuid.UUID
		)
		if err := rows.Scan(&kind, pg.UUID(&target)); err != nil {
			return f, fmt.Errorf("scan suppression: %w", err)
		}
		if kind == string(models.SuppressChannel) {
			f.SuppressedChannels[target] = true
		} else {
			f.SuppressedVideos[target] = true
		}
	}
	if err := rows.Err(); err != nil {
		return f, fmt.Errorf("read suppressions: %w", err)
	}
	if watchedSince == nil {
		return f, nil
	}

	watched, err := s.db.QueryContext(ctx, `select distinct video_id from recommendation.views
		where viewer_key = $1 and video_id = any($2::uuid[]) and viewed_at > $3`,
		viewer.String(), pg.UUIDs(ids), *watchedSince)
	if err != nil {
		return f, fmt.Errorf("read watched: %w", err)
	}
	defer func() { _ = watched.Close() }()
	for watched.Next() {
		var id uuid.UUID
		if err := watched.Scan(pg.UUID(&id)); err != nil {
			return f, fmt.Errorf("scan watched: %w", err)
		}
		f.Watched[id] = true
	}

	return f, watched.Err()
}

// SetSuppression records a not-interested signal and returns when it was
// first recorded: setting one twice keeps the original time.
func (s *Store) SetSuppression(
	ctx context.Context,
	viewer uuid.UUID,
	kind models.SuppressionKind,
	target uuid.UUID,
	now time.Time,
) (time.Time, error) {
	var created time.Time
	err := s.db.QueryRowContext(ctx, `with ins as (
			insert into recommendation.suppressions (viewer_id, kind, target_id, created_at)
			values ($1, $2, $3, $4) on conflict do nothing returning created_at)
		select created_at from ins
		union all
		select created_at from recommendation.suppressions
		where viewer_id = $1 and kind = $2 and target_id = $3
		limit 1`, viewer.String(), string(kind), target.String(), now).Scan(&created)
	if err != nil {
		return time.Time{}, fmt.Errorf("set suppression: %w", err)
	}

	return created, nil
}

// ClearSuppression removes a suppression; clearing one that does not exist
// succeeds.
func (s *Store) ClearSuppression(
	ctx context.Context, viewer uuid.UUID, kind models.SuppressionKind, target uuid.UUID,
) error {
	if _, err := s.db.ExecContext(ctx, `delete from recommendation.suppressions
		where viewer_id = $1 and kind = $2 and target_id = $3`,
		viewer.String(), string(kind), target.String()); err != nil {
		return fmt.Errorf("clear suppression: %w", err)
	}

	return nil
}

// ResetSignals erases a viewer's model and records when, so an event from
// before the reset that arrives after it is not applied. Suppressions,
// subscriptions and watch history stay: a reset forgets inferred interests,
// not explicit choices.
func (s *Store) ResetSignals(ctx context.Context, viewer uuid.UUID, now time.Time) error {
	return pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `delete from recommendation.affinities
			where viewer_id = $1`, viewer.String()); err != nil {
			return fmt.Errorf("reset affinities: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `insert into recommendation.viewers
			(viewer_id, reset_at, updated_at) values ($1, $2, $2)
			on conflict (viewer_id) do update set reset_at = excluded.reset_at,
				updated_at = excluded.updated_at`, viewer.String(), now); err != nil {
			return fmt.Errorf("record reset: %w", err)
		}

		return nil
	})
}

// Snapshot returns a trending snapshot, or ErrNotFound.
func (s *Store) Snapshot(
	ctx context.Context, region string, category *uuid.UUID,
) (*models.TrendingSnapshot, error) {
	cat := nilUUID
	if category != nil {
		cat = *category
	}
	snap := &models.TrendingSnapshot{Region: region, CategoryID: category}
	err := s.db.QueryRowContext(ctx, `select computed_at from recommendation.trending_snapshots
		where region = $1 and category_id = $2`, region, cat.String()).Scan(&snap.ComputedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read snapshot: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `select video_id, rank, score, velocity
		from recommendation.trending where region = $1 and category_id = $2 order by rank`,
		region, cat.String())
	if err != nil {
		return nil, fmt.Errorf("read snapshot entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var e models.TrendingEntry
		if err := rows.Scan(pg.UUID(&e.VideoID), &e.Rank, &e.Score, &e.Velocity); err != nil {
			return nil, fmt.Errorf("scan snapshot entry: %w", err)
		}
		snap.Items = append(snap.Items, e)
	}

	return snap, rows.Err()
}

const profileColumns = `name, description, recency, popularity, affinity, covisitation,
	diversity_penalty, candidate_pool_size, active, created_at, updated_at`

func scanProfile(row interface{ Scan(...any) error }) (models.Profile, error) {
	var p models.Profile
	err := row.Scan(&p.Name, &p.Description, &p.Weights.Recency, &p.Weights.Popularity,
		&p.Weights.Affinity, &p.Weights.Covisitation, &p.Weights.DiversityPenalty,
		&p.CandidatePoolSize, &p.Active, &p.CreatedAt, &p.UpdatedAt)

	return p, err
}

// SyncProfiles implements models.ProfileStore. The weights are
// configuration, so they are overwritten; which profile is active is the
// database's, so it is kept.
func (s *Store) SyncProfiles(
	ctx context.Context,
	profiles []models.Profile,
	fallback string,
) error {
	return pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, p := range profiles {
			w := p.Weights
			if _, err := tx.ExecContext(ctx, `insert into recommendation.profiles (name,
				description, recency, popularity, affinity, covisitation, diversity_penalty,
				candidate_pool_size) values ($1, $2, $3, $4, $5, $6, $7, $8)
				on conflict (name) do update set description = excluded.description,
					recency = excluded.recency, popularity = excluded.popularity,
					affinity = excluded.affinity, covisitation = excluded.covisitation,
					diversity_penalty = excluded.diversity_penalty,
					candidate_pool_size = excluded.candidate_pool_size, updated_at = now()
				where (profiles.description, profiles.recency, profiles.popularity,
					profiles.affinity, profiles.covisitation, profiles.diversity_penalty,
					profiles.candidate_pool_size) is distinct from (excluded.description,
					excluded.recency, excluded.popularity, excluded.affinity,
					excluded.covisitation, excluded.diversity_penalty,
					excluded.candidate_pool_size)`,
				p.Name, p.Description, w.Recency, w.Popularity, w.Affinity, w.Covisitation,
				w.DiversityPenalty, p.CandidatePoolSize); err != nil {
				return fmt.Errorf("sync profile %s: %w", p.Name, err)
			}
		}
		names := make([]string, len(profiles))
		for i, p := range profiles {
			names[i] = p.Name
		}
		// A profile dropped from configuration cannot stay active.
		if _, err := tx.ExecContext(ctx, `update recommendation.profiles set active = false,
			updated_at = now() where active and not (name = any($1::text[]))`,
			pgTextArray(names)); err != nil {
			return fmt.Errorf("deactivate removed profile: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `update recommendation.profiles set active = true,
			updated_at = now() where name = $1
			and not exists (select 1 from recommendation.profiles where active)`,
			fallback); err != nil {
			return fmt.Errorf("activate fallback profile: %w", err)
		}

		return nil
	})
}

// Profiles implements models.ProfileStore.
func (s *Store) Profiles(ctx context.Context) ([]models.Profile, error) {
	rows, err := s.db.QueryContext(ctx, `select `+profileColumns+`
		from recommendation.profiles order by name`)
	if err != nil {
		return nil, fmt.Errorf("read profiles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.Profile
	for rows.Next() {
		p, err := scanProfile(rows)
		if err != nil {
			return nil, fmt.Errorf("scan profile: %w", err)
		}
		out = append(out, p)
	}

	return out, rows.Err()
}

// ActivateProfile implements models.ProfileStore.
func (s *Store) ActivateProfile(ctx context.Context, name string) (*models.Profile, error) {
	var p models.Profile
	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `select exists (select 1 from recommendation.profiles
			where name = $1)`, name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return models.ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `update recommendation.profiles set active = false,
			updated_at = now() where active and name <> $1`, name); err != nil {
			return err
		}
		var err error
		p, err = scanProfile(tx.QueryRowContext(ctx, `update recommendation.profiles
			set active = true, updated_at = case when active then updated_at else now() end
			where name = $1 returning `+profileColumns, name))

		return err
	})
	if errors.Is(err, models.ErrNotFound) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("activate profile: %w", err)
	}

	return &p, nil
}
