package services

import (
	"context"
	"database/sql"
	"fmt"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// ContractVisibility maps a visibility onto the published enum.
func ContractVisibility(v models.Visibility) playlistscontract.Visibility {
	switch v {
	case models.VisibilityPublic:
		return playlistscontract.Visibility_VISIBILITY_PUBLIC
	case models.VisibilityUnlisted:
		return playlistscontract.Visibility_VISIBILITY_UNLISTED
	case models.VisibilityPrivate:
		return playlistscontract.Visibility_VISIBILITY_PRIVATE
	}

	return playlistscontract.Visibility_VISIBILITY_UNSPECIFIED
}

// ContractKind maps a kind onto the published enum.
func ContractKind(k models.Kind) playlistscontract.Kind {
	switch k {
	case models.KindUser:
		return playlistscontract.Kind_KIND_USER
	case models.KindWatchLater:
		return playlistscontract.Kind_KIND_WATCH_LATER
	case models.KindLiked:
		return playlistscontract.Kind_KIND_LIKED
	}

	return playlistscontract.Kind_KIND_UNSPECIFIED
}

// enqueueChanged announces a change to a user playlist. System playlists are
// private by construction and nothing downstream indexes them, so their
// changes are not published.
func (s *Service) enqueueChanged(
	ctx context.Context,
	tx *sql.Tx,
	p *models.Playlist,
	change playlistscontract.Change,
) error {
	if p.Kind != models.KindUser {
		return nil
	}

	return s.outbox.Enqueue(ctx, tx, playlistscontract.SubjectPlaylistChanged,
		&playlistscontract.PlaylistsPlaylistChanged{
			PlaylistId: p.ID.String(),
			OwnerId:    p.OwnerID.String(),
			Change:     change,
			Visibility: ContractVisibility(p.Visibility),
			OccurredAt: timestamppb.New(s.clock()),
		})
}

// channelOf finds the channel a playlist by owner is attributed to. It is
// best effort: a user without a channel, or a users module that cannot
// answer, leaves the playlist unattributed rather than failing the write.
func (s *Service) channelOf(ctx context.Context, owner uuid.UUID) *uuid.UUID {
	res, err := s.users.GetChannelForUser(ctx,
		&userscontract.GetChannelForUserRequest{UserId: owner.String()})
	if err != nil {
		s.degrade(ctx, "users", "GetChannelForUser", err)
		return nil
	}

	if id, ok := parseID(res.GetChannel().GetId()); ok {
		return &id
	}

	return nil
}

// ListPlaylists implements models.PlaylistService.
func (s *Service) ListPlaylists(
	ctx context.Context,
	filter models.PlaylistFilter,
) ([]*models.Playlist, bool, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = s.config.Pages.DefaultLimit
	}

	var after any
	if filter.After != nil {
		after = filter.After.String()
	}

	calls := 0
	var (
		list []*models.Playlist
		err  error
	)
	if filter.Channel != nil {
		list, err = s.channelPlaylists(ctx, *filter.Channel, after, limit)
		calls++
	} else {
		owner := uuid.Nil()
		if filter.Owner != nil {
			owner = *filter.Owner
		}
		list, err = queryPlaylists(ctx, s.db, `select `+playlistColumns+`
			from playlist.playlists p
			where p.owner_id = $1 and ($2::uuid is null or p.id < $2::uuid)
			order by p.id desc limit $3`, owner.String(), after, limit+1)
	}
	if err != nil {
		return nil, false, err
	}

	more := len(list) > limit
	if more {
		list = list[:limit]
	}

	n, err := s.fillThumbnails(ctx, list)
	if err != nil {
		return nil, false, err
	}
	s.recordCalls(ctx, "playlists", calls+n)

	return list, more, nil
}

// channelPlaylists lists a channel's public user playlists. A playlist is
// the channel's when it was attributed to it, or when the channel's owner
// made it: users says who that is, and when users cannot answer the
// attributed ones alone are served.
func (s *Service) channelPlaylists(
	ctx context.Context,
	channel uuid.UUID,
	after any,
	limit int,
) ([]*models.Playlist, error) {
	var owner any
	res, err := s.users.GetChannels(ctx,
		&userscontract.GetChannelsRequest{ChannelIds: []string{channel.String()}})
	if err != nil {
		s.degrade(ctx, "users", "GetChannels", err)
	} else if id, ok := parseID(res.GetChannels()[channel.String()].GetUserId()); ok {
		owner = id.String()
	}

	list, err := queryPlaylists(ctx, s.db, `select `+playlistColumns+`
		from playlist.playlists p
		where p.kind = 'user' and p.visibility = 'public'
			and (p.channel_id = $1 or p.owner_id = $2::uuid)
			and ($3::uuid is null or p.id < $3::uuid)
		order by p.id desc limit $4`, channel.String(), owner, after, limit+1)
	if err != nil {
		return nil, err
	}

	for _, p := range list {
		if p.ChannelID == nil {
			p.ChannelID = &channel
		}
	}

	return list, nil
}

// fillThumbnails gives each playlist the thumbnail of its first available
// item, in one GetVideos call for the whole list, and reports how many port
// calls it made. Only a published video that is not private lends its
// thumbnail, so the image is safe for whoever sees the playlist. If video
// cannot answer, the playlists are served without thumbnails.
func (s *Service) fillThumbnails(ctx context.Context, list []*models.Playlist) (int, error) {
	ids := make([]uuid.UUID, 0, len(list))
	for _, p := range list {
		if p.ItemCount > 0 {
			ids = append(ids, p.ID)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}

	rows, err := s.db.QueryContext(
		ctx,
		`select distinct on (i.playlist_id) i.playlist_id, i.video_id
		from playlist.items i
		left join playlist.video_states vs on vs.video_id = i.video_id
		where i.playlist_id = any($1::uuid[]) and coalesce(vs.state, 'available') = 'available'
		order by i.playlist_id, i.position, i.id`,
		pg.UUIDs(ids),
	)
	if err != nil {
		return 0, fmt.Errorf("playlists: read first items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	first := map[uuid.UUID]string{}
	var videoIDs []string
	for rows.Next() {
		var playlist, video uuid.UUID
		if err := rows.Scan(pg.UUID(&playlist), pg.UUID(&video)); err != nil {
			return 0, fmt.Errorf("playlists: scan first item: %w", err)
		}
		first[playlist] = video.String()
		videoIDs = append(videoIDs, video.String())
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("playlists: read first items: %w", err)
	}
	if len(videoIDs) == 0 {
		return 0, nil
	}

	res, err := s.video.GetVideos(ctx, &videocontract.GetVideosRequest{VideoIds: videoIDs})
	if err != nil {
		s.degrade(ctx, "video", "GetVideos", err)
		return 1, nil
	}

	for _, p := range list {
		v := res.GetVideos()[first[p.ID]]
		if v.GetStatus() == videocontract.Status_STATUS_PUBLISHED &&
			v.GetVisibility() != videocontract.Visibility_VISIBILITY_PRIVATE {
			p.ThumbnailURL = v.GetThumbnailUrl()
		}
	}

	return 1, nil
}

// CreatePlaylist implements models.PlaylistService.
func (s *Service) CreatePlaylist(
	ctx context.Context,
	owner uuid.UUID,
	in models.NewPlaylist,
) (*models.Playlist, error) {
	visibility := in.Visibility
	if visibility == "" {
		visibility = models.VisibilityPrivate
	}

	p := &models.Playlist{
		ID:          uuid.NewV7(),
		OwnerID:     owner,
		ChannelID:   s.channelOf(ctx, owner),
		Kind:        models.KindUser,
		Title:       in.Title,
		Description: in.Description,
		Visibility:  visibility,
		CreatedAt:   s.clock(),
	}
	p.UpdatedAt = p.CreatedAt

	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := insertPlaylist(ctx, tx, p); err != nil {
			return err
		}

		return s.enqueueChanged(ctx, tx, p, playlistscontract.Change_CHANGE_CREATED)
	})
	if err != nil {
		return nil, err
	}

	return p, nil
}

// FindPlaylist implements models.PlaylistService. A playlist the viewer may
// not see is reported as absent, so the answer does not confirm it exists.
func (s *Service) FindPlaylist(
	ctx context.Context,
	id uuid.UUID,
	viewer *uuid.UUID,
) (*models.Playlist, error) {
	p, err := getPlaylist(ctx, s.db, id, false)
	if err != nil {
		return nil, err
	}
	if !p.VisibleTo(viewer) {
		return nil, models.ErrNotFound
	}

	return p, nil
}

// GetPlaylist implements models.PlaylistService.
func (s *Service) GetPlaylist(
	ctx context.Context,
	id uuid.UUID,
	viewer *uuid.UUID,
) (*models.Playlist, error) {
	p, err := s.FindPlaylist(ctx, id, viewer)
	if err != nil {
		return nil, err
	}

	n, err := s.fillThumbnails(ctx, []*models.Playlist{p})
	if err != nil {
		return nil, err
	}
	s.recordCalls(ctx, "playlist", n)

	return p, nil
}

// GetPlaylistsByID reads a batch of playlists, with thumbnails, for the
// published port. Unknown ids are absent.
func (s *Service) GetPlaylistsByID(
	ctx context.Context,
	ids []uuid.UUID,
) ([]*models.Playlist, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	list, err := queryPlaylists(ctx, s.db, `select `+playlistColumns+`
		from playlist.playlists p where p.id = any($1::uuid[]) order by p.id`, pg.UUIDs(ids))
	if err != nil {
		return nil, err
	}

	n, err := s.fillThumbnails(ctx, list)
	if err != nil {
		return nil, err
	}
	s.recordCalls(ctx, "port", n)

	return list, nil
}

// owned locks a playlist the caller must own.
func owned(ctx context.Context, tx *sql.Tx, id, caller uuid.UUID) (*models.Playlist, error) {
	p, err := getPlaylist(ctx, tx, id, true)
	if err != nil {
		return nil, err
	}
	if !p.OwnedBy(caller) {
		return nil, models.ErrForbidden
	}

	return p, nil
}

// UpdatePlaylist implements models.PlaylistService. A system playlist keeps
// its title and stays private; its description may change.
func (s *Service) UpdatePlaylist(
	ctx context.Context,
	id, caller uuid.UUID,
	patch models.PlaylistPatch,
) (*models.Playlist, error) {
	// Attribution is looked up before the row is locked, so the lock is not
	// held across a port call.
	var channel *uuid.UUID
	if patch.Visibility != nil && *patch.Visibility == models.VisibilityPublic {
		channel = s.channelOf(ctx, caller)
	}

	var p *models.Playlist
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if p, err = owned(ctx, tx, id, caller); err != nil {
			return err
		}

		if p.Kind.System() {
			if patch.Title != nil && *patch.Title != p.Title {
				return models.Conflict("a system playlist cannot be retitled")
			}
			if patch.Visibility != nil && *patch.Visibility != models.VisibilityPrivate {
				return models.Conflict("a system playlist cannot be made %s", *patch.Visibility)
			}
		}

		changed := false
		if patch.Title != nil && *patch.Title != p.Title {
			p.Title, changed = *patch.Title, true
		}
		if patch.Description != nil && *patch.Description != p.Description {
			p.Description, changed = *patch.Description, true
		}
		if patch.Visibility != nil && *patch.Visibility != p.Visibility {
			p.Visibility, changed = *patch.Visibility, true
		}
		if p.ChannelID == nil && channel != nil {
			p.ChannelID, changed = channel, true
		}
		if !changed {
			return nil
		}

		p.UpdatedAt = s.clock()
		if _, err := tx.ExecContext(ctx, `update playlist.playlists set title = $2,
			description = $3, visibility = $4, channel_id = $5, updated_at = $6 where id = $1`,
			p.ID.String(), p.Title, p.Description, string(p.Visibility), pg.Nullable(p.ChannelID),
			p.UpdatedAt,
		); err != nil {
			return fmt.Errorf("playlists: update playlist: %w", err)
		}

		return s.enqueueChanged(ctx, tx, p, playlistscontract.Change_CHANGE_UPDATED)
	})
	if err != nil {
		return nil, err
	}

	if _, err := s.fillThumbnails(ctx, []*models.Playlist{p}); err != nil {
		return nil, err
	}

	return p, nil
}

// DeletePlaylist implements models.PlaylistService. System playlists cannot
// be deleted.
func (s *Service) DeletePlaylist(ctx context.Context, id, caller uuid.UUID) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := owned(ctx, tx, id, caller)
		if err != nil {
			return err
		}
		if p.Kind.System() {
			return models.Conflict("a system playlist cannot be deleted")
		}

		if _, err := tx.ExecContext(ctx,
			`delete from playlist.playlists where id = $1`, p.ID.String()); err != nil {
			return fmt.Errorf("playlists: delete playlist: %w", err)
		}

		return s.enqueueChanged(ctx, tx, p, playlistscontract.Change_CHANGE_DELETED)
	})
}

// SystemPlaylist implements models.PlaylistService.
func (s *Service) SystemPlaylist(
	ctx context.Context,
	owner uuid.UUID,
	kind models.Kind,
) (*models.Playlist, error) {
	if !kind.System() {
		return nil, fmt.Errorf("playlists: %q is not a system playlist", kind)
	}

	var p *models.Playlist
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		p, err = s.systemPlaylist(ctx, tx, owner, kind, false)
		return err
	})
	if err != nil {
		return nil, err
	}

	n, err := s.fillThumbnails(ctx, []*models.Playlist{p})
	if err != nil {
		return nil, err
	}
	s.recordCalls(ctx, "playlist", n)

	return p, nil
}
