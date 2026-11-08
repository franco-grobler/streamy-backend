package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lib/pq"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/users/models"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

var (
	_ models.Profiles = (*Store)(nil)
	_ models.Channels = (*Store)(nil)
	_ models.Viewers  = (*Store)(nil)
)

// HandleRules decide which handles may be claimed.
type HandleRules struct {
	// Reserved handles can never be claimed. Matched ignoring case.
	Reserved []string
	// Retention is how long a released handle is held against reuse.
	Retention time.Duration
}

// Store implements models.Profiles and models.Channels over the users schema.
type Store struct {
	db       *sql.DB
	outbox   *outbox.Outbox
	reserved map[string]bool
	// retention is how long a released handle is held.
	retention time.Duration
}

// NewStore returns a Store writing events to ob.
func NewStore(db *sql.DB, ob *outbox.Outbox, rules HandleRules) *Store {
	reserved := make(map[string]bool, len(rules.Reserved))
	for _, h := range rules.Reserved {
		reserved[NormalizeHandle(h)] = true
	}

	return &Store{db: db, outbox: ob, reserved: reserved, retention: rules.Retention}
}

const selectProfile = `
	select p.auth_id, p.display_name, p.description, p.country, p.created_at, p.updated_at,
		c.avatar_key, c.branding_updated_at
	from users.profiles p
	left join users.channels c on c.owner_id = p.auth_id
	where p.auth_id = $1`

// GetProfile implements models.Profiles.
func (s *Store) GetProfile(ctx context.Context, id uuid.UUID) (*models.Profile, error) {
	return getProfile(ctx, s.db, id)
}

func getProfile(ctx context.Context, q pg.Querier, id uuid.UUID) (*models.Profile, error) {
	var (
		p                    models.Profile
		description, country sql.NullString
		avatar               sql.NullString
		version              sql.NullTime
	)

	err := q.QueryRowContext(ctx, selectProfile, id.String()).Scan(
		pg.UUID(&p.ID), &p.DisplayName, &description, &country, &p.CreatedAt, &p.UpdatedAt,
		&avatar, &version,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get profile: %w", err)
	}

	p.Description = nullable(description)
	p.Country = nullable(country)
	p.Avatar = image(avatar, version)

	return &p, nil
}

// UpdateProfile implements models.Profiles. A change of country is a change
// of the channel's too, so it publishes channel.updated for a user who has
// one.
func (s *Store) UpdateProfile(
	ctx context.Context,
	id uuid.UUID,
	u models.ProfileUpdate,
) (*models.Profile, error) {
	var updated *models.Profile

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var current sql.NullString
		err := tx.QueryRowContext(ctx,
			`select country from users.profiles where auth_id = $1 for update`, id.String(),
		).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return models.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock profile: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `
			update users.profiles set
				display_name = coalesce($2, display_name),
				description = case when $3 then $4 else description end,
				country = case when $5 then $6 else country end,
				updated_at = now()
			where auth_id = $1`,
			id.String(),
			u.DisplayName,
			u.Description.Set, fieldValue(u.Description),
			u.Country.Set, fieldValue(u.Country),
		); err != nil {
			return fmt.Errorf("update profile: %w", err)
		}

		if u.Country.Set && !sameString(nullable(current), fieldValue(u.Country)) {
			var channelID string
			err := tx.QueryRowContext(ctx,
				`select id from users.channels where owner_id = $1`, id.String(),
			).Scan(&channelID)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return fmt.Errorf("find channel: %w", err)
			default:
				if err := s.outbox.Enqueue(ctx, tx, userscontract.SubjectChannelUpdated,
					channelUpdated(channelID, userscontract.ChannelField_CHANNEL_FIELD_COUNTRY),
				); err != nil {
					return err
				}
			}
		}

		updated, err = getProfile(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}

	return updated, nil
}

// GetPreferences implements models.Profiles.
func (s *Store) GetPreferences(ctx context.Context, id uuid.UUID) (*models.Preferences, error) {
	var (
		p       models.Preferences
		quality sql.NullString
		rate    sql.NullFloat64
	)

	err := s.db.QueryRowContext(ctx, `
		select language, region, restricted_mode, autoplay, default_quality, default_playback_rate
		from users.preferences where auth_id = $1`, id.String(),
	).Scan(&p.Language, &p.Region, &p.RestrictedMode, &p.Autoplay, &quality, &rate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get preferences: %w", err)
	}

	p.DefaultQuality = nullable(quality)
	if rate.Valid {
		r := float32(rate.Float64)
		p.DefaultPlaybackRate = &r
	}

	return &p, nil
}

// ReplacePreferences implements models.Profiles.
func (s *Store) ReplacePreferences(
	ctx context.Context,
	id uuid.UUID,
	p models.Preferences,
) (*models.Preferences, error) {
	_, err := s.db.ExecContext(
		ctx,
		`
		insert into users.preferences
			(auth_id, language, region, restricted_mode, autoplay, default_quality, default_playback_rate)
		values ($1, $2, $3, $4, $5, $6, $7)
		on conflict (auth_id) do update set
			language = excluded.language,
			region = excluded.region,
			restricted_mode = excluded.restricted_mode,
			autoplay = excluded.autoplay,
			default_quality = excluded.default_quality,
			default_playback_rate = excluded.default_playback_rate,
			updated_at = now()`,
		id.String(),
		p.Language,
		p.Region,
		p.RestrictedMode,
		p.Autoplay,
		p.DefaultQuality,
		p.DefaultPlaybackRate,
	)
	if pg.IsForeignKeyViolation(err) {
		return nil, models.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("replace preferences: %w", err)
	}

	return &p, nil
}

// RestrictedModes implements models.Viewers, in one query however many
// viewers are asked about.
func (s *Store) RestrictedModes(
	ctx context.Context,
	ids []uuid.UUID,
	fallback bool,
) (map[uuid.UUID]bool, error) {
	found := make(map[uuid.UUID]bool, len(ids))
	if len(ids) == 0 {
		return found, nil
	}

	var profiles, restricted []uuid.UUID
	err := s.db.QueryRowContext(ctx, `
		select
			array_agg(p.auth_id),
			array_agg(p.auth_id) filter (where coalesce(f.restricted_mode, $2))
		from users.profiles p
		left join users.preferences f on f.auth_id = p.auth_id
		where p.auth_id = any($1::uuid[])`,
		pg.UUIDs(ids), fallback,
	).Scan(pg.UUIDArray(&profiles), pg.UUIDArray(&restricted))
	if err != nil {
		return nil, fmt.Errorf("get restricted modes: %w", err)
	}

	for _, id := range profiles {
		found[id] = false
	}
	for _, id := range restricted {
		found[id] = true
	}

	return found, nil
}

const selectChannel = `
	select c.id, c.owner_id, c.handle, c.title, c.description, p.country, c.keywords,
		c.avatar_key, c.banner_key, c.branding_updated_at, c.created_at, c.updated_at
	from users.channels c
	join users.profiles p on p.auth_id = c.owner_id`

// CreateChannel implements models.Channels: it claims the handle and
// publishes channel.created in one transaction.
func (s *Store) CreateChannel(
	ctx context.Context,
	owner uuid.UUID,
	c models.NewChannel,
) (*models.Channel, error) {
	if err := s.checkHandleRules(c.Handle); err != nil {
		return nil, err
	}

	id := uuid.NewV7()
	var created *models.Channel

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			insert into users.channels (id, owner_id, handle, title, description)
			values ($1, $2, $3, $4, $5)`,
			id.String(), owner.String(), c.Handle, c.Title, c.Description,
		)
		switch {
		case pg.IsForeignKeyViolation(err):
			return models.ErrNotFound
		case pg.IsUniqueViolation(err, "channels_owner_id_key"):
			return models.ErrChannelExists
		case err != nil:
			return fmt.Errorf("insert channel: %w", err)
		}

		if err := s.claimHandle(ctx, tx, c.Handle, id); err != nil {
			return err
		}

		if err := s.outbox.Enqueue(
			ctx,
			tx,
			userscontract.SubjectChannelCreated,
			&userscontract.UsersChannelCreated{
				ChannelId:  id.String(),
				UserId:     owner.String(),
				Handle:     c.Handle,
				OccurredAt: timestamppb.Now(),
			},
		); err != nil {
			return err
		}

		created, err = getChannel(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}

	return created, nil
}

// claimHandle records handle as held by channel, reclaiming a released one
// whose retention has passed. The row lock settles two callers racing for one
// handle; the primary key settles two racing to create it.
func (s *Store) claimHandle(
	ctx context.Context,
	tx *sql.Tx,
	handle string,
	channel uuid.UUID,
) error {
	key := NormalizeHandle(handle)

	var (
		holder   sql.NullString
		released sql.NullTime
	)
	err := tx.QueryRowContext(ctx,
		`select channel_id, released_at from users.handles where handle = $1 for update`, key,
	).Scan(&holder, &released)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err := tx.ExecContext(ctx,
			`insert into users.handles (handle, channel_id) values ($1, $2)`, key, channel.String())
		if pg.IsUniqueViolation(err, "handles_pkey") {
			return &models.HandleUnavailableError{Handle: handle, Reason: models.HandleTaken}
		}
		if err != nil {
			return fmt.Errorf("claim handle: %w", err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("look up handle: %w", err)
	}

	if reason, held := s.heldReason(holder, released); held {
		return &models.HandleUnavailableError{Handle: handle, Reason: reason}
	}

	if _, err := tx.ExecContext(ctx, `
		update users.handles set channel_id = $2, claimed_at = now(), released_at = null
		where handle = $1`, key, channel.String(),
	); err != nil {
		return fmt.Errorf("reclaim handle: %w", err)
	}

	return nil
}

// heldReason reports whether a handle row still holds the handle, and why.
func (s *Store) heldReason(
	holder sql.NullString,
	released sql.NullTime,
) (models.HandleReason, bool) {
	if holder.Valid {
		return models.HandleTaken, true
	}
	if released.Valid && time.Since(released.Time) < s.retention {
		return models.HandleRecentlyReleased, true
	}

	return "", false
}

// checkHandleRules applies the rules that need no database.
func (s *Store) checkHandleRules(handle string) error {
	if !ValidHandle(handle) {
		return &models.HandleUnavailableError{Handle: handle, Reason: models.HandleInvalid}
	}
	if s.reserved[NormalizeHandle(handle)] {
		return &models.HandleUnavailableError{Handle: handle, Reason: models.HandleReserved}
	}

	return nil
}

// CheckHandle implements models.Channels.
func (s *Store) CheckHandle(ctx context.Context, handle string) error {
	if err := s.checkHandleRules(handle); err != nil {
		return err
	}

	var (
		holder   sql.NullString
		released sql.NullTime
	)
	err := s.db.QueryRowContext(
		ctx,
		`select channel_id, released_at from users.handles where handle = $1`,
		NormalizeHandle(handle),
	).Scan(&holder, &released)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check handle: %w", err)
	}

	if reason, held := s.heldReason(holder, released); held {
		return &models.HandleUnavailableError{Handle: handle, Reason: reason}
	}

	return nil
}

// GetChannel implements models.Channels.
func (s *Store) GetChannel(ctx context.Context, id uuid.UUID) (*models.Channel, error) {
	return getChannel(ctx, s.db, id)
}

func getChannel(ctx context.Context, q pg.Querier, id uuid.UUID) (*models.Channel, error) {
	return oneChannel(ctx, q, selectChannel+` where c.id = $1`, id.String())
}

// GetChannels implements models.Channels. Links are not loaded: no consumer
// of a hydrated list renders them.
func (s *Store) GetChannels(
	ctx context.Context,
	ids []uuid.UUID,
) (map[uuid.UUID]*models.Channel, error) {
	found := make(map[uuid.UUID]*models.Channel, len(ids))
	if len(ids) == 0 {
		return found, nil
	}

	channels, err := queryChannels(
		ctx,
		s.db,
		selectChannel+` where c.id = any($1::uuid[])`,
		pg.UUIDs(ids),
	)
	if err != nil {
		return nil, err
	}

	for _, c := range channels {
		found[c.ID] = c
	}

	return found, nil
}

// GetChannelByHandle implements models.Channels. Matching ignores case.
func (s *Store) GetChannelByHandle(ctx context.Context, handle string) (*models.Channel, error) {
	return oneChannel(ctx, s.db,
		selectChannel+` join users.handles h on h.channel_id = c.id where h.handle = $1`,
		NormalizeHandle(handle))
}

// GetChannelForUser implements models.Channels.
func (s *Store) GetChannelForUser(ctx context.Context, userID uuid.UUID) (*models.Channel, error) {
	return oneChannel(ctx, s.db, selectChannel+` where c.owner_id = $1`, userID.String())
}

// UpdateChannel implements models.Channels. It publishes channel.updated
// listing the fields whose values moved, and nothing when none did.
func (s *Store) UpdateChannel(
	ctx context.Context,
	id uuid.UUID,
	u models.ChannelUpdate,
) (*models.Channel, error) {
	var updated *models.Channel

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		current, err := oneChannel(
			ctx,
			tx,
			selectChannel+` where c.id = $1 for update of c`,
			id.String(),
		)
		if err != nil {
			return err
		}

		changed := changedChannelFields(current, u)

		if _, err := tx.ExecContext(ctx, `
			update users.channels set
				title = coalesce($2, title),
				description = case when $3 then $4 else description end,
				keywords = case when $5 then $6::text[] else keywords end,
				updated_at = now()
			where id = $1`,
			id.String(),
			u.Title,
			u.Description.Set, fieldValue(u.Description),
			u.Keywords != nil, keywordsArg(u.Keywords),
		); err != nil {
			return fmt.Errorf("update channel: %w", err)
		}

		if u.Links != nil {
			if err := replaceLinks(ctx, tx, id, *u.Links); err != nil {
				return err
			}
		}

		if len(changed) > 0 {
			if err := s.outbox.Enqueue(ctx, tx, userscontract.SubjectChannelUpdated,
				channelUpdated(id.String(), changed...)); err != nil {
				return err
			}
		}

		updated, err = getChannel(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}

	return updated, nil
}

// changedChannelFields lists what an update moves.
func changedChannelFields(c *models.Channel, u models.ChannelUpdate) []userscontract.ChannelField {
	var changed []userscontract.ChannelField

	if u.Title != nil && *u.Title != c.Title {
		changed = append(changed, userscontract.ChannelField_CHANNEL_FIELD_TITLE)
	}
	if u.Description.Set && !sameString(c.Description, fieldValue(u.Description)) {
		changed = append(changed, userscontract.ChannelField_CHANNEL_FIELD_DESCRIPTION)
	}
	if u.Keywords != nil && !slices.Equal(c.Keywords, *u.Keywords) {
		changed = append(changed, userscontract.ChannelField_CHANNEL_FIELD_KEYWORDS)
	}
	if u.Links != nil && !slices.Equal(c.Links, *u.Links) {
		changed = append(changed, userscontract.ChannelField_CHANNEL_FIELD_LINKS)
	}

	return changed
}

func replaceLinks(ctx context.Context, tx *sql.Tx, id uuid.UUID, links []models.ChannelLink) error {
	if _, err := tx.ExecContext(
		ctx,
		`delete from users.channel_links where channel_id = $1`,
		id.String(),
	); err != nil {
		return fmt.Errorf("clear links: %w", err)
	}

	for i, link := range links {
		if _, err := tx.ExecContext(ctx, `
			insert into users.channel_links (channel_id, position, title, url) values ($1, $2, $3, $4)`,
			id.String(), i, link.Title, link.URL,
		); err != nil {
			return fmt.Errorf("insert link: %w", err)
		}
	}

	return nil
}

// ReplaceBranding implements models.Channels. The keys are the channel's
// own, so they rarely change; the new version is what makes it news. A nil
// key keeps that image, and channel.updated names only the images replaced.
//
// The two images share one version, so replacing one also gives the other a
// new URL, for the same image: a cache in front of the store fetches it once
// more, and nothing is served stale.
func (s *Store) ReplaceBranding(
	ctx context.Context,
	id uuid.UUID,
	avatarKey, bannerKey *string,
) (*models.Channel, error) {
	var changed []userscontract.ChannelField
	if avatarKey != nil {
		changed = append(changed, userscontract.ChannelField_CHANNEL_FIELD_AVATAR)
	}
	if bannerKey != nil {
		changed = append(changed, userscontract.ChannelField_CHANNEL_FIELD_BANNER)
	}
	if len(changed) == 0 {
		return nil, errors.New("replace branding: no image to replace")
	}

	var updated *models.Channel

	err := pg.InTx(ctx, s.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			update users.channels set
				avatar_key = coalesce($2, avatar_key),
				banner_key = coalesce($3, banner_key),
				branding_updated_at = now(),
				updated_at = now()
			where id = $1`, id.String(), avatarKey, bannerKey)
		if err != nil {
			return fmt.Errorf("replace branding: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return models.ErrNotFound
		}

		if err := s.outbox.Enqueue(
			ctx,
			tx,
			userscontract.SubjectChannelUpdated,
			channelUpdated(id.String(), changed...),
		); err != nil {
			return err
		}

		updated, err = getChannel(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}

	return updated, nil
}

func oneChannel(
	ctx context.Context,
	q pg.Querier,
	query string,
	args ...any,
) (*models.Channel, error) {
	channels, err := queryChannels(ctx, q, query, args...)
	if err != nil {
		return nil, err
	}
	if len(channels) == 0 {
		return nil, models.ErrNotFound
	}

	c := channels[0]
	if c.Links, err = links(ctx, q, c.ID); err != nil {
		return nil, err
	}

	return c, nil
}

func queryChannels(
	ctx context.Context,
	q pg.Querier,
	query string,
	args ...any,
) ([]*models.Channel, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query channels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var channels []*models.Channel
	for rows.Next() {
		var (
			c                    models.Channel
			description, country sql.NullString
			keywords             pq.StringArray
			avatar, banner       sql.NullString
			version              sql.NullTime
		)
		if err := rows.Scan(
			pg.UUID(
				&c.ID,
			),
			pg.UUID(&c.OwnerID),
			&c.Handle,
			&c.Title,
			&description,
			&country,
			&keywords,
			&avatar,
			&banner,
			&version,
			&c.CreatedAt,
			&c.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan channel: %w", err)
		}

		c.Description = nullable(description)
		c.Country = nullable(country)
		c.Keywords = []string(keywords)
		c.Avatar = image(avatar, version)
		c.Banner = image(banner, version)
		channels = append(channels, &c)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query channels: %w", err)
	}

	return channels, nil
}

func links(ctx context.Context, q pg.Querier, id uuid.UUID) ([]models.ChannelLink, error) {
	rows, err := q.QueryContext(
		ctx,
		`select title, url from users.channel_links where channel_id = $1 order by position`,
		id.String(),
	)
	if err != nil {
		return nil, fmt.Errorf("query links: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.ChannelLink
	for rows.Next() {
		var l models.ChannelLink
		if err := rows.Scan(&l.Title, &l.URL); err != nil {
			return nil, fmt.Errorf("scan link: %w", err)
		}
		out = append(out, l)
	}

	return out, rows.Err()
}

func channelUpdated(
	id string,
	fields ...userscontract.ChannelField,
) *userscontract.UsersChannelUpdated {
	return &userscontract.UsersChannelUpdated{
		ChannelId:     id,
		ChangedFields: fields,
		OccurredAt:    timestamppb.Now(),
	}
}

func nullable(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}

	v := strings.TrimRight(s.String, " ")
	return &v
}

func image(key sql.NullString, version sql.NullTime) *models.Image {
	if !key.Valid {
		return nil
	}

	return &models.Image{Key: key.String, Version: version.Time}
}

// fieldValue is the value a Field writes: nil when it clears.
func fieldValue(f models.Field[string]) *string {
	if !f.Set || f.Clear {
		return nil
	}

	return &f.Value
}

func sameString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}

	return *a == *b
}

func keywordsArg(k *[]string) any {
	if k == nil {
		return nil
	}
	if *k == nil {
		return pq.StringArray{}
	}

	return pq.StringArray(*k)
}
