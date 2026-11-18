package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

const notificationColumns = `id, recipient_id, kind, subject_id, video_id, channel_id,
	comment_id, coalesce(body, ''), fanout_job_id, read_at, created_at`

type scanner interface {
	Scan(dest ...any) error
}

func scanNotification(row scanner) (models.Notification, error) {
	var (
		n    models.Notification
		kind string
	)
	err := row.Scan(pg.UUID(&n.ID), pg.UUID(&n.RecipientID), &kind, pg.UUID(&n.SubjectID),
		pg.NullUUID(&n.VideoID), pg.NullUUID(&n.ChannelID), pg.NullUUID(&n.CommentID),
		&n.Body, pg.NullUUID(&n.FanoutJobID), &n.ReadAt, &n.CreatedAt)
	n.Kind = models.Kind(kind)
	if n.ReadAt != nil {
		at := n.ReadAt.UTC()
		n.ReadAt = &at
	}
	n.CreatedAt = n.CreatedAt.UTC()

	return n, err
}

// ListInbox implements models.InboxService.
func (s *Service) ListInbox(
	ctx context.Context,
	user uuid.UUID,
	f models.InboxFilter,
) ([]models.Notification, bool, error) {
	limit := max(f.Limit, 1)

	var before any
	if f.Before != nil {
		before = f.Before.String()
	}

	rows, err := s.db.QueryContext(ctx, `select `+notificationColumns+`
		from notification.notifications
		where recipient_id = $1 and ($2::uuid is null or id < $2::uuid)
			and (not $3 or read_at is null)
		order by id desc limit $4`,
		user.String(), before, f.UnreadOnly, limit+1)
	if err != nil {
		return nil, false, wrap("list inbox", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.Notification
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return nil, false, wrap("list inbox", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, false, wrap("list inbox", err)
	}

	more := len(out) > limit
	if more {
		out = out[:limit]
	}

	return out, more, nil
}

// Hydrate implements models.InboxService. Videos and channels are each
// fetched in one batched call; a call that fails leaves its labels out
// rather than failing the inbox.
func (s *Service) Hydrate(
	ctx context.Context,
	items []models.Notification,
) map[uuid.UUID]models.Display {
	var videoIDs, channelIDs []string
	seenV, seenC := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for _, n := range items {
		if n.VideoID != nil && !seenV[*n.VideoID] {
			seenV[*n.VideoID] = true
			videoIDs = append(videoIDs, n.VideoID.String())
		}
		if n.ChannelID != nil && !seenC[*n.ChannelID] {
			seenC[*n.ChannelID] = true
			channelIDs = append(channelIDs, n.ChannelID.String())
		}
	}

	videos := map[string]*videocontract.Video{}
	if len(videoIDs) > 0 {
		res, err := s.ports.Video.GetVideos(
			ctx,
			&videocontract.GetVideosRequest{VideoIds: videoIDs},
		)
		if err != nil {
			s.logger.WarnContext(ctx, "inbox rendered without video titles", "error", err)
		} else {
			videos = res.GetVideos()
		}
	}

	channels := map[string]*userscontract.Channel{}
	if len(channelIDs) > 0 {
		res, err := s.ports.Users.GetChannels(ctx,
			&userscontract.GetChannelsRequest{ChannelIds: channelIDs})
		if err != nil {
			s.logger.WarnContext(ctx, "inbox rendered without channel names", "error", err)
		} else {
			channels = res.GetChannels()
		}
	}

	out := make(map[uuid.UUID]models.Display, len(items))
	for _, n := range items {
		var d models.Display
		if n.VideoID != nil {
			if v, ok := videos[n.VideoID.String()]; ok {
				d.Title, d.ThumbnailURL = v.GetTitle(), v.GetThumbnailUrl()
			}
		}
		if n.ChannelID != nil {
			if c, ok := channels[n.ChannelID.String()]; ok {
				if d.Title == "" {
					d.Title = c.GetTitle()
				}
				if d.ThumbnailURL == "" {
					d.ThumbnailURL = c.GetAvatarUrl()
				}
			}
		}
		if d != (models.Display{}) {
			out[n.ID] = d
		}
	}

	return out
}

// UnreadCount implements models.InboxService, from the counter.
func (s *Service) UnreadCount(ctx context.Context, user uuid.UUID) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`select count from notification.unread_counts where user_id = $1`, user.String(),
	).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}

	return n, wrap("unread count", err)
}

// UnreadCounts reads the counters of several users at once, for the port.
// Users with no counter are absent.
func (s *Service) UnreadCounts(
	ctx context.Context,
	users []uuid.UUID,
) (map[uuid.UUID]int64, error) {
	rows, err := s.db.QueryContext(ctx, `select user_id, count from notification.unread_counts
		where user_id = any($1::uuid[])`, pg.UUIDs(users))
	if err != nil {
		return nil, wrap("unread counts", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[uuid.UUID]int64, len(users))
	for rows.Next() {
		var (
			id uuid.UUID
			n  int64
		)
		if err := rows.Scan(pg.UUID(&id), &n); err != nil {
			return nil, wrap("unread counts", err)
		}
		out[id] = n
	}

	return out, wrap("unread counts", rows.Err())
}

// decrement lowers a user's unread count, never below zero.
func decrement(ctx context.Context, tx *sql.Tx, user uuid.UUID, n int64) error {
	if n == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `update notification.unread_counts
		set count = greatest(count - $2, 0) where user_id = $1`, user.String(), n)

	return wrap("decrement unread count", err)
}

// MarkRead implements models.InboxService. Marking a read notification again
// changes nothing.
func (s *Service) MarkRead(ctx context.Context, user, id uuid.UUID) (*models.Notification, error) {
	var out models.Notification
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		n, err := scanNotification(tx.QueryRowContext(ctx, `select `+notificationColumns+`
			from notification.notifications where recipient_id = $1 and id = $2 for update`,
			user.String(), id.String()))
		if errors.Is(err, sql.ErrNoRows) {
			return models.ErrNotFound
		}
		if err != nil {
			return wrap("mark read", err)
		}

		if !n.Read() {
			now := s.clock()
			if _, err := tx.ExecContext(ctx, `update notification.notifications set read_at = $3
				where recipient_id = $1 and id = $2`, user.String(), id.String(), now); err != nil {
				return wrap("mark read", err)
			}
			n.ReadAt = &now
			if err := decrement(ctx, tx, user, 1); err != nil {
				return err
			}
		}
		out = n

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &out, nil
}

// MarkAllRead implements models.InboxService. The counter is lowered by what
// this call marked rather than zeroed, so a notification written meanwhile
// is not lost from the badge.
func (s *Service) MarkAllRead(ctx context.Context, user uuid.UUID) (int64, error) {
	var left int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var marked int64
		if err := tx.QueryRowContext(ctx, `with marked as (
				update notification.notifications set read_at = $2
				where recipient_id = $1 and read_at is null returning 1
			) select count(*) from marked`, user.String(), s.clock()).Scan(&marked); err != nil {
			return wrap("mark all read", err)
		}
		if err := decrement(ctx, tx, user, marked); err != nil {
			return err
		}

		err := tx.QueryRowContext(ctx,
			`select count from notification.unread_counts where user_id = $1`, user.String(),
		).Scan(&left)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		return wrap("mark all read", err)
	})

	return left, err
}

// Dismiss implements models.InboxService.
func (s *Service) Dismiss(ctx context.Context, user, id uuid.UUID) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var readAt *time.Time
		err := tx.QueryRowContext(ctx, `delete from notification.notifications
			where recipient_id = $1 and id = $2 returning read_at`,
			user.String(), id.String()).Scan(&readAt)
		if errors.Is(err, sql.ErrNoRows) {
			return models.ErrNotFound
		}
		if err != nil {
			return wrap("dismiss", err)
		}

		if _, err := tx.ExecContext(ctx, `delete from notification.delivery_attempts
			where notification_id = $1 and state = 'queued'`, id.String()); err != nil {
			return wrap("dismiss", err)
		}

		if readAt == nil {
			return decrement(ctx, tx, user, 1)
		}

		return nil
	})
}

const preferenceColumns = `user_id, default_level, kinds, push, email,
	coalesce(quiet_hours_start, ''), coalesce(quiet_hours_end, ''), coalesce(time_zone, '')`

func scanPreferences(row scanner) (uuid.UUID, models.Preferences, error) {
	var (
		id    uuid.UUID
		p     models.Preferences
		level string
		kinds []byte
	)
	if err := row.Scan(pg.UUID(&id), &level, &kinds, &p.Push, &p.Email,
		&p.QuietHoursStart, &p.QuietHoursEnd, &p.TimeZone); err != nil {
		return id, p, err
	}
	p.DefaultLevel = models.Level(level)

	var raw map[string]bool
	if err := json.Unmarshal(kinds, &raw); err != nil {
		return id, p, wrap("decode preference kinds", err)
	}
	p.Kinds = make(map[models.Kind]bool, len(raw))
	for k, v := range raw {
		p.Kinds[models.Kind(k)] = v
	}

	return id, p, nil
}

// GetPreferences implements models.InboxService. A user who has set nothing
// gets the defaults.
func (s *Service) GetPreferences(ctx context.Context, user uuid.UUID) (models.Preferences, error) {
	_, p, err := scanPreferences(s.db.QueryRowContext(ctx, `select `+preferenceColumns+`
		from notification.preferences where user_id = $1`, user.String()))
	if errors.Is(err, sql.ErrNoRows) {
		return models.DefaultPreferences(), nil
	}
	if err != nil {
		return models.Preferences{}, wrap("get preferences", err)
	}

	return p, nil
}

var timeOfDay = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// validatePreferences checks what the specification cannot express.
func validatePreferences(p models.Preferences) error {
	if !p.DefaultLevel.Valid() {
		return &models.InvalidError{Field: "defaultLevel", Reason: "not a level"}
	}
	for k := range p.Kinds {
		if !k.Valid() {
			return &models.InvalidError{Field: "kinds", Reason: "unknown kind " + string(k)}
		}
	}
	if (p.QuietHoursStart == "") != (p.QuietHoursEnd == "") {
		return &models.InvalidError{
			Field:  "quietHoursEnd",
			Reason: "quiet hours need both a start and an end",
		}
	}
	for field, v := range map[string]string{
		"quietHoursStart": p.QuietHoursStart, "quietHoursEnd": p.QuietHoursEnd,
	} {
		if v != "" && !timeOfDay.MatchString(v) {
			return &models.InvalidError{Field: field, Reason: "not a time of day, HH:MM"}
		}
	}
	if p.TimeZone != "" {
		if _, err := time.LoadLocation(p.TimeZone); err != nil {
			return &models.InvalidError{Field: "timeZone", Reason: "not an IANA time zone"}
		}
	}

	return nil
}

// ReplacePreferences implements models.InboxService.
func (s *Service) ReplacePreferences(
	ctx context.Context,
	user uuid.UUID,
	p models.Preferences,
) (models.Preferences, error) {
	if p.Kinds == nil {
		p.Kinds = map[models.Kind]bool{}
	}
	if err := validatePreferences(p); err != nil {
		return models.Preferences{}, err
	}

	kinds, err := json.Marshal(p.Kinds)
	if err != nil {
		return models.Preferences{}, wrap("encode preference kinds", err)
	}

	nullable := func(v string) any {
		if v == "" {
			return nil
		}
		return v
	}

	_, stored, err := scanPreferences(
		s.db.QueryRowContext(
			ctx,
			`insert into notification.preferences
			(user_id, default_level, kinds, push, email, quiet_hours_start, quiet_hours_end,
			time_zone, updated_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		on conflict (user_id) do update set default_level = excluded.default_level,
			kinds = excluded.kinds, push = excluded.push, email = excluded.email,
			quiet_hours_start = excluded.quiet_hours_start,
			quiet_hours_end = excluded.quiet_hours_end, time_zone = excluded.time_zone,
			updated_at = excluded.updated_at
		returning `+preferenceColumns,
			user.String(),
			string(p.DefaultLevel),
			pg.JSON(kinds),
			p.Push,
			p.Email,
			nullable(
				p.QuietHoursStart,
			),
			nullable(p.QuietHoursEnd),
			nullable(p.TimeZone),
			s.clock(),
		),
	)
	if err != nil {
		return models.Preferences{}, wrap("replace preferences", err)
	}

	return stored, nil
}

const deviceColumns = `id, user_id, platform, token, coalesce(name, ''), registered_at,
	last_delivery_at`

func scanDevice(row scanner) (*models.Device, error) {
	var (
		d        models.Device
		platform string
	)
	if err := row.Scan(pg.UUID(&d.ID), pg.UUID(&d.UserID), &platform, &d.Token, &d.Name,
		&d.RegisteredAt, &d.LastDeliveryAt); err != nil {
		return nil, err
	}
	d.Platform = models.Platform(platform)
	d.RegisteredAt = d.RegisteredAt.UTC()
	if d.LastDeliveryAt != nil {
		at := d.LastDeliveryAt.UTC()
		d.LastDeliveryAt = &at
	}

	return &d, nil
}

// RegisterDevice implements models.InboxService. A token names one device,
// so registering a known token again returns that device, moved to the
// caller if another user held it.
func (s *Service) RegisterDevice(
	ctx context.Context,
	user uuid.UUID,
	d models.NewDevice,
) (*models.Device, error) {
	var name any
	if d.Name != "" {
		name = d.Name
	}

	dev, err := scanDevice(s.db.QueryRowContext(ctx, `insert into notification.devices
			(id, user_id, platform, token, name, registered_at)
		values ($1, $2, $3, $4, $5, $6)
		on conflict (token) do update set user_id = excluded.user_id,
			platform = excluded.platform, name = excluded.name,
			registered_at = excluded.registered_at
		returning `+deviceColumns,
		uuid.NewV7().String(), user.String(), string(d.Platform), d.Token, name, s.clock()))

	return dev, wrap("register device", err)
}

// DeregisterDevice implements models.InboxService. Pushes still queued for
// the device go with it.
func (s *Service) DeregisterDevice(ctx context.Context, user, id uuid.UUID) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`delete from notification.devices where id = $1 and user_id = $2`,
			id.String(), user.String())
		if err != nil {
			return wrap("deregister device", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return models.ErrNotFound
		}

		_, err = tx.ExecContext(ctx,
			`delete from notification.delivery_attempts where device_id = $1`, id.String())

		return wrap("deregister device", err)
	})
}

// channelExists asks users whether a channel exists. When users cannot be
// reached the answer is assumed yes: a level stored against a channel that
// turns out not to exist is inert, and refusing the write would make the
// bell depend on another module's availability.
func (s *Service) channelExists(ctx context.Context, channel uuid.UUID) bool {
	res, err := s.ports.Users.GetChannels(ctx,
		&userscontract.GetChannelsRequest{ChannelIds: []string{channel.String()}})
	if err != nil {
		s.logger.WarnContext(ctx, "bell level stored without checking the channel",
			"channel_id", channel, "error", err)
		return true
	}
	_, ok := res.GetChannels()[channel.String()]

	return ok
}

// SetLevel implements models.InboxService.
func (s *Service) SetLevel(
	ctx context.Context,
	user, channel uuid.UUID,
	level models.Level,
) (models.Subscription, error) {
	if !level.Valid() {
		return models.Subscription{}, &models.InvalidError{Field: "level", Reason: "not a level"}
	}
	if !s.channelExists(ctx, channel) {
		return models.Subscription{}, models.ErrNotFound
	}

	_, err := s.db.ExecContext(ctx, `insert into notification.subscriptions
			(channel_id, user_id, level, updated_at) values ($1, $2, $3, $4)
		on conflict (channel_id, user_id) do update
		set level = excluded.level, updated_at = excluded.updated_at`,
		channel.String(), user.String(), string(level), s.clock())
	if err != nil {
		return models.Subscription{}, wrap("set level", err)
	}

	return models.Subscription{ChannelID: channel, Level: level}, nil
}

// ResetLevel implements models.InboxService. Resetting a level that was
// never set succeeds.
func (s *Service) ResetLevel(ctx context.Context, user, channel uuid.UUID) error {
	if !s.channelExists(ctx, channel) {
		return models.ErrNotFound
	}

	_, err := s.db.ExecContext(ctx,
		`delete from notification.subscriptions where channel_id = $1 and user_id = $2`,
		channel.String(), user.String())

	return wrap("reset level", err)
}

// GetLevel implements models.InboxService. It reads only the stored level,
// without asking users whether the channel exists: a channel that does not
// has no level, which is the answer either way.
func (s *Service) GetLevel(
	ctx context.Context,
	user, channel uuid.UUID,
) (models.Level, bool, error) {
	var level string
	err := s.db.QueryRowContext(ctx, `select level from notification.subscriptions
		where channel_id = $1 and user_id = $2`, channel.String(), user.String()).Scan(&level)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, wrap("get level", err)
	}

	return models.Level(level), true, nil
}
