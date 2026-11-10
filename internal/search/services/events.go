package services

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// occurredAt is when the event's change happened: the payload's own
// timestamp, or the envelope's when the payload carries none.
func occurredAt(ts *timestamppb.Timestamp, msg bus.Message) time.Time {
	if ts != nil && ts.IsValid() && !ts.AsTime().IsZero() {
		return ts.AsTime().UTC().Truncate(time.Microsecond)
	}

	return msg.OccurredAt.UTC().Truncate(time.Microsecond)
}

// change is what an event asks of one entity's document.
type change int

const (
	// refresh re-reads the entity from its owner and indexes it if it is
	// public, removing it otherwise.
	refresh change = iota
	// hide removes the document without asking anyone: the event already
	// says it must not be findable.
	hide
	// erase removes the document for good.
	erase
)

// apply runs one event against one entity under the entity's state lock. An
// event older than the last one applied is discarded, so a redelivered or
// late event cannot undo a newer one; a deleted entity stays deleted. The
// owner is asked for current values on a refresh, so what is indexed is
// never older than the event that prompted it.
func (s *Service) apply(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	rawID string,
	typ models.EntityType,
	at time.Time,
	what change,
) error {
	s.track(msg.ID, at)
	defer flight.done(msg.ID)

	id, ok := parseID(rawID)
	if !ok {
		s.logger.WarnContext(ctx, "event names no valid entity", "subject", msg.Subject,
			"id", rawID)
		return nil
	}

	st, err := lockState(ctx, tx, id, typ, s.clock())
	if err != nil {
		return err
	}
	if st.Deleted || (what != erase && at.Before(st.LastEventAt)) {
		s.logger.DebugContext(ctx, "ignoring a stale event", "subject", msg.Subject, "id", rawID,
			"occurred_at", at, "applied", st.LastEventAt)
		return nil
	}

	indexed := false
	if what == refresh {
		d, err := s.fetchDocument(ctx, typ, id)
		if err != nil {
			return err
		}
		if d != nil {
			if err := upsertDocument(ctx, tx, liveTable, d); err != nil {
				return err
			}
			indexed = true
		}
	}
	if !indexed {
		if err := removeDocument(ctx, tx, id); err != nil {
			return err
		}
	}

	return saveState(ctx, tx, id, msg.ID, at, s.clock(), !indexed, what == erase)
}

// fetchDocument builds an entity's document from its owner, or returns nil
// when the owner says it is gone or not public. A failed call is an error, so
// the event is redelivered rather than applied without the facts.
func (s *Service) fetchDocument(
	ctx context.Context,
	typ models.EntityType,
	id uuid.UUID,
) (*models.Document, error) {
	docs, err := s.fetchDocuments(ctx, typ, []uuid.UUID{id})
	if err != nil {
		return nil, err
	}

	return docs[id], nil
}

// fetchDocuments builds documents for a batch of one type in one port call
// (two for videos, whose counters come from engagement). Entities that are
// gone or not public are absent from the result.
func (s *Service) fetchDocuments(
	ctx context.Context,
	typ models.EntityType,
	ids []uuid.UUID,
) (map[uuid.UUID]*models.Document, error) {
	raw := make([]string, len(ids))
	for i, id := range ids {
		raw[i] = id.String()
	}

	switch typ {
	case models.TypeVideo:
		return s.videoDocuments(ctx, raw)
	case models.TypeChannel:
		return s.channelDocuments(ctx, raw)
	case models.TypePlaylist:
		return s.playlistDocuments(ctx, raw)
	}

	return nil, fmt.Errorf("search: unknown entity type %q", typ)
}

func (s *Service) videoDocuments(
	ctx context.Context,
	ids []string,
) (map[uuid.UUID]*models.Document, error) {
	res, err := s.ports.Video.GetVideos(ctx, &videocontract.GetVideosRequest{VideoIds: ids})
	if err != nil {
		return nil, fmt.Errorf("search: GetVideos: %w", err)
	}

	// Counters are ranking signals, not facts the index depends on: without
	// them a video is indexed with none.
	stats, err := s.ports.Engagement.GetVideoStats(ctx,
		&engagementcontract.GetVideoStatsRequest{VideoIds: ids})
	if err != nil {
		s.degrade(ctx, "engagement", "GetVideoStats", err)
	}

	out := map[uuid.UUID]*models.Document{}
	for _, v := range res.GetVideos() {
		id, ok := parseID(v.GetId())
		if !ok || !publicVideo(v) {
			continue
		}

		duration := v.GetDurationSeconds()
		d := &models.Document{
			EntityID:        id,
			Type:            models.TypeVideo,
			Title:           v.GetTitle(),
			Description:     v.GetDescription(),
			Keywords:        strings.Join(v.GetTags(), " "),
			PublishedAt:     v.GetPublishedAt().AsTime().UTC(),
			DurationSeconds: &duration,
			AgeRestricted:   v.GetAgeRestricted(),
			IndexedAt:       s.clock(),
			SourceUpdatedAt: v.GetUpdatedAt().AsTime().UTC(),
		}
		if channel, ok := parseID(v.GetChannelId()); ok {
			d.ChannelID = &channel
		}
		st := stats.GetStats()[v.GetId()]
		d.Views, d.Likes = st.GetViews(), st.GetLikes()

		out[id] = d
	}

	return out, nil
}

func (s *Service) channelDocuments(
	ctx context.Context,
	ids []string,
) (map[uuid.UUID]*models.Document, error) {
	res, err := s.ports.Users.GetChannels(ctx, &userscontract.GetChannelsRequest{ChannelIds: ids})
	if err != nil {
		return nil, fmt.Errorf("search: GetChannels: %w", err)
	}

	out := map[uuid.UUID]*models.Document{}
	for _, c := range res.GetChannels() {
		id, ok := parseID(c.GetId())
		if !ok {
			continue
		}

		keywords := append([]string{strings.TrimPrefix(c.GetHandle(), "@")}, c.GetKeywords()...)
		d := &models.Document{
			EntityID:    id,
			Type:        models.TypeChannel,
			Title:       c.GetTitle(),
			Description: c.GetDescription(),
			Keywords:    strings.TrimSpace(strings.Join(keywords, " ")),
			ChannelID:   &id,
			PublishedAt: c.GetCreatedAt().AsTime().UTC(),
			IndexedAt:   s.clock(),
		}
		if owner, ok := parseID(c.GetUserId()); ok {
			d.OwnerID = &owner
		}

		out[id] = d
	}

	return out, nil
}

func (s *Service) playlistDocuments(
	ctx context.Context,
	ids []string,
) (map[uuid.UUID]*models.Document, error) {
	res, err := s.ports.Playlists.GetPlaylists(ctx,
		&playlistscontract.GetPlaylistsRequest{PlaylistIds: ids})
	if err != nil {
		return nil, fmt.Errorf("search: GetPlaylists: %w", err)
	}

	out := map[uuid.UUID]*models.Document{}
	for _, p := range res.GetPlaylists() {
		id, ok := parseID(p.GetId())
		if !ok || p.GetVisibility() != playlistscontract.Visibility_VISIBILITY_PUBLIC ||
			p.GetKind() != playlistscontract.Kind_KIND_USER {
			continue
		}

		d := &models.Document{
			EntityID:        id,
			Type:            models.TypePlaylist,
			Title:           p.GetTitle(),
			Description:     p.GetDescription(),
			PublishedAt:     p.GetUpdatedAt().AsTime().UTC(),
			IndexedAt:       s.clock(),
			SourceUpdatedAt: p.GetUpdatedAt().AsTime().UTC(),
		}
		if channel, ok := parseID(p.GetChannelId()); ok {
			d.ChannelID = &channel
		}
		if owner, ok := parseID(p.GetOwnerId()); ok {
			d.OwnerID = &owner
		}

		out[id] = d
	}

	return out, nil
}

// OnVideoPublished indexes a newly published video, if it is public, and
// records how long it took to become findable.
func (s *Service) OnVideoPublished(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoPublished,
) error {
	at := occurredAt(p.GetOccurredAt(), msg)
	if err := s.apply(ctx, tx, msg, p.GetVideoId(), models.TypeVideo, at, refresh); err != nil {
		return err
	}

	s.metrics.indexLag.Record(ctx, s.now().Sub(at).Seconds())

	return nil
}

// indexedVideoFields are the video fields the index holds.
var indexedVideoFields = []videocontract.VideoField{
	videocontract.VideoField_VIDEO_FIELD_TITLE,
	videocontract.VideoField_VIDEO_FIELD_DESCRIPTION,
	videocontract.VideoField_VIDEO_FIELD_TAGS,
	videocontract.VideoField_VIDEO_FIELD_DURATION,
	videocontract.VideoField_VIDEO_FIELD_CAPTIONS,
	videocontract.VideoField_VIDEO_FIELD_AGE_RESTRICTED,
}

// OnVideoUpdated reindexes a video when a field the index holds changed, and
// ignores the event otherwise.
func (s *Service) OnVideoUpdated(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoUpdated,
) error {
	if !slices.ContainsFunc(p.GetChangedFields(), func(f videocontract.VideoField) bool {
		return slices.Contains(indexedVideoFields, f)
	}) {
		return nil
	}

	return s.apply(ctx, tx, msg, p.GetVideoId(), models.TypeVideo,
		occurredAt(p.GetOccurredAt(), msg), refresh)
}

// OnVideoVisibilityChanged removes a video that is no longer public at once,
// without a port call, and records the exposure window; a video made public
// is re-read and indexed.
func (s *Service) OnVideoVisibilityChanged(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoVisibilityChanged,
) error {
	at := occurredAt(p.GetOccurredAt(), msg)
	if p.GetCurrent() == videocontract.Visibility_VISIBILITY_PUBLIC {
		return s.apply(ctx, tx, msg, p.GetVideoId(), models.TypeVideo, at, refresh)
	}

	if err := s.apply(ctx, tx, msg, p.GetVideoId(), models.TypeVideo, at, hide); err != nil {
		return err
	}
	s.metrics.visibilityLag.Record(ctx, s.now().Sub(at).Seconds())

	return nil
}

// OnVideoDeleted removes a video for good.
func (s *Service) OnVideoDeleted(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoDeleted,
) error {
	at := occurredAt(p.GetOccurredAt(), msg)
	if err := s.apply(ctx, tx, msg, p.GetVideoId(), models.TypeVideo, at, erase); err != nil {
		return err
	}
	s.metrics.visibilityLag.Record(ctx, s.now().Sub(at).Seconds())

	return nil
}

// OnChannelCreated indexes a new channel.
func (s *Service) OnChannelCreated(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *userscontract.UsersChannelCreated,
) error {
	return s.apply(ctx, tx, msg, p.GetChannelId(), models.TypeChannel,
		occurredAt(p.GetOccurredAt(), msg), refresh)
}

// indexedChannelFields are the channel fields the index holds.
var indexedChannelFields = []userscontract.ChannelField{
	userscontract.ChannelField_CHANNEL_FIELD_HANDLE,
	userscontract.ChannelField_CHANNEL_FIELD_TITLE,
	userscontract.ChannelField_CHANNEL_FIELD_DESCRIPTION,
	userscontract.ChannelField_CHANNEL_FIELD_KEYWORDS,
}

// OnChannelUpdated reindexes a channel when a field the index holds changed.
func (s *Service) OnChannelUpdated(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *userscontract.UsersChannelUpdated,
) error {
	if !slices.ContainsFunc(p.GetChangedFields(), func(f userscontract.ChannelField) bool {
		return slices.Contains(indexedChannelFields, f)
	}) {
		return nil
	}

	return s.apply(ctx, tx, msg, p.GetChannelId(), models.TypeChannel,
		occurredAt(p.GetOccurredAt(), msg), refresh)
}

// OnPlaylistChanged indexes a public playlist and removes any other; a
// deleted one is removed for good.
func (s *Service) OnPlaylistChanged(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *playlistscontract.PlaylistsPlaylistChanged,
) error {
	what := refresh
	switch {
	case p.GetChange() == playlistscontract.Change_CHANGE_DELETED:
		what = erase
	case p.GetVisibility() != playlistscontract.Visibility_VISIBILITY_PUBLIC:
		what = hide
	}

	return s.apply(ctx, tx, msg, p.GetPlaylistId(), models.TypePlaylist,
		occurredAt(p.GetOccurredAt(), msg), what)
}

// OnProfileDeleted removes the deleted user's channels, their videos and the
// user's playlists, for good.
func (s *Service) OnProfileDeleted(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *userscontract.UsersProfileDeleted,
) error {
	user, _ := parseID(p.GetUserId())
	channels := parseIDs(p.GetChannelIds())

	rows, err := tx.QueryContext(ctx, `delete from search.documents
		where (type = 'channel' and (entity_id = any($1::uuid[]) or owner_id = $2::uuid))
			or (type = 'video' and channel_id = any($1::uuid[]))
			or (type = 'playlist' and owner_id = $2::uuid)
		returning entity_id`, pg.UUIDs(channels), user.String())
	if err != nil {
		return fmt.Errorf("search: remove a deleted user's documents: %w", err)
	}

	var removed []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(pg.UUID(&id)); err != nil {
			_ = rows.Close()
			return fmt.Errorf("search: scan removed document: %w", err)
		}
		removed = append(removed, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("search: remove a deleted user's documents: %w", err)
	}

	// Their channels are tombstoned even when they were never indexed, so a
	// late channel event cannot bring one back.
	if _, err := tx.ExecContext(ctx, `insert into search.index_state (entity_id, type,
		last_event_at, applied_at, last_event_id, removed, deleted)
		select id, 'channel', $2, $3, $4, true, true from unnest($1::uuid[]) as id
		on conflict (entity_id) do nothing`,
		pg.UUIDs(channels), occurredAt(p.GetOccurredAt(), msg), s.clock(), msg.ID.String(),
	); err != nil {
		return fmt.Errorf("search: tombstone channels: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `update search.index_state set removed = true,
		deleted = true, last_event_id = $2, applied_at = $3
		where entity_id = any($1::uuid[])`,
		pg.UUIDs(append(removed, channels...)), msg.ID.String(), s.clock()); err != nil {
		return fmt.Errorf("search: tombstone documents: %w", err)
	}

	if len(removed) > 0 {
		s.logger.InfoContext(ctx, "removed a deleted user's documents", "user_id", p.GetUserId(),
			"documents", len(removed))
	}

	return nil
}
