package services_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/search"
	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/internal/search/searchtest"
	"github.com/franco-grobler/streamy-backend/internal/search/services"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
)

// ids runs a query and returns the ids of what it found, in order.
func ids(t *testing.T, e *searchtest.Env, q models.Query) []uuid.UUID {
	t.Helper()

	res, err := e.Service.Search(t.Context(), q, nil)
	require.NoError(t, err)

	out := make([]uuid.UUID, len(res.Items))
	for i, r := range res.Items {
		out[i] = r.ID
	}

	return out
}

func find(t *testing.T, e *searchtest.Env, text string) []uuid.UUID {
	t.Helper()
	return ids(t, e, models.Query{Text: text})
}

func TestNewRequiresPorts(t *testing.T) {
	_, err := services.New(nil, services.Ports{}, search.Config{})
	assert.Error(t, err)
}

func TestPublishedVideoIsFindable(t *testing.T) {
	e := searchtest.New(t)
	channel := uuid.NewV7()
	id := e.PublishVideo(t, channel, "Learning to juggle", "Three balls, then four", "circus")

	assert.Equal(t, []uuid.UUID{id}, find(t, e, "juggling"), "stemmed: juggling finds juggle")
	assert.Equal(t, []uuid.UUID{id}, find(t, e, "circus"), "tags are indexed")
	assert.Equal(t, []uuid.UUID{id}, find(t, e, "balls"), "the description is indexed")
	assert.Empty(t, find(t, e, "knitting"))

	d, err := e.Service.GetDocument(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, models.TypeVideo, d.Type)
	assert.Equal(t, "Learning to juggle", d.Title)
	assert.Equal(t, "circus", d.Keywords)
	require.NotNil(t, d.ChannelID)
	assert.Equal(t, channel, *d.ChannelID)
	require.NotNil(t, d.DurationSeconds)
	assert.Equal(t, int32(60), *d.DurationSeconds)
	assert.Contains(t, d.Text, "'juggl'")
	require.NotNil(t, d.State)
	assert.True(t, d.State.LastEventAt.Equal(e.Clock.Now()))
	assert.False(t, d.State.Removed)
	assert.NotNil(t, d.State.LastEventID)

	_, err = e.Service.GetDocument(t.Context(), uuid.NewV7())
	assert.ErrorIs(t, err, models.ErrNotFound)
}

// Title outranks keywords, which outrank the description.
func TestRankingWeighsTheTitle(t *testing.T) {
	e := searchtest.New(t)
	channel := uuid.NewV7()
	inDescription := e.PublishVideo(t, channel, "A day out", "We saw a volcano erupt")
	inTitle := e.PublishVideo(t, channel, "Volcano eruption", "A day out")
	inTags := e.PublishVideo(t, channel, "A day out", "Nothing much", "volcano")

	assert.Equal(t, []uuid.UUID{inTitle, inTags, inDescription}, find(t, e, "volcano"))

	res, err := e.Service.Search(t.Context(), models.Query{Text: "volcano"}, nil)
	require.NoError(t, err)
	require.Len(t, res.Items, 3)
	assert.Greater(t, res.Items[0].Score, res.Items[1].Score)
	assert.Greater(t, res.Items[1].Score, res.Items[2].Score)
}

// Queries use web-search syntax: quoted phrases, OR and exclusions.
func TestWebSearchSyntax(t *testing.T) {
	e := searchtest.New(t)
	channel := uuid.NewV7()
	red := e.PublishVideo(t, channel, "Red panda at the zoo", "")
	giant := e.PublishVideo(t, channel, "Giant panda eating", "")
	redFox := e.PublishVideo(t, channel, "Red fox in the snow", "")

	assert.ElementsMatch(t, []uuid.UUID{red, giant}, find(t, e, "panda"))
	assert.Equal(t, []uuid.UUID{red}, find(t, e, `"red panda"`))
	assert.Equal(t, []uuid.UUID{giant}, find(t, e, "panda -red"))
	assert.ElementsMatch(t, []uuid.UUID{giant, redFox}, find(t, e, "giant or fox"))
	assert.Empty(t, find(t, e, "the"), "a query of stop words matches nothing")
}

// A video hidden after it was indexed disappears from results as soon as
// the event is applied: its document is deleted, not flagged.
func TestHiddenVideoDisappears(t *testing.T) {
	e := searchtest.New(t)
	id := e.PublishVideo(t, uuid.NewV7(), "Secret recipe", "")
	require.Equal(t, []uuid.UUID{id}, find(t, e, "recipe"))
	fetched := e.Video.Count("GetVideos")

	searchtest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: id.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
			OccurredAt: e.At(time.Second),
		}, e.Service.OnVideoVisibilityChanged)

	assert.Empty(t, find(t, e, "recipe"))
	assert.False(t, e.Indexed(t, id), "the text is gone from the index, not filtered")
	assert.Equal(t, fetched, e.Video.Count("GetVideos"), "hiding asks nobody")

	searchtest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: id.String(), Current: videocontract.Visibility_VISIBILITY_UNLISTED,
			OccurredAt: e.At(2 * time.Second),
		}, e.Service.OnVideoVisibilityChanged)
	assert.Empty(t, find(t, e, "recipe"), "unlisted is listed nowhere")

	searchtest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: id.String(), Current: videocontract.Visibility_VISIBILITY_PUBLIC,
			OccurredAt: e.At(3 * time.Second),
		}, e.Service.OnVideoVisibilityChanged)
	assert.Equal(t, []uuid.UUID{id}, find(t, e, "recipe"), "made public again, it returns")
}

// Query-time filtering is the second layer: a video hidden at its source
// whose event has not arrived yet is still not returned.
func TestQueryTimeBackstop(t *testing.T) {
	e := searchtest.New(t)
	channel := uuid.NewV7()
	hidden := e.PublishVideo(t, channel, "Holiday photos", "")
	deleted := e.PublishVideo(t, channel, "Holiday plans", "")
	kept := e.PublishVideo(t, channel, "Holiday packing", "")

	v := e.Video.Get(hidden.String())
	v.Visibility = videocontract.Visibility_VISIBILITY_PRIVATE
	e.Video.Put(v)
	e.Video.Remove(deleted.String())

	assert.Equal(t, []uuid.UUID{kept}, find(t, e, "holiday"))
	assert.True(t, e.Indexed(t, hidden), "the index has not caught up; the backstop held")
}

// An event older than the one last applied is discarded.
func TestStaleEventsAreIgnored(t *testing.T) {
	e := searchtest.New(t)
	id := e.PublishVideo(t, uuid.NewV7(), "Original title", "")

	// The title changes and its update is applied.
	v := e.Video.Get(id.String())
	v.Title = "Renamed title"
	e.Video.Put(v)
	searchtest.Apply(t, e, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
		VideoId:       id.String(),
		ChangedFields: []videocontract.VideoField{videocontract.VideoField_VIDEO_FIELD_TITLE},
		OccurredAt:    e.At(2 * time.Second),
	}, e.Service.OnVideoUpdated)

	// The video is then hidden; a redelivered update from before that must
	// not bring it back.
	searchtest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: id.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
			OccurredAt: e.At(3 * time.Second),
		}, e.Service.OnVideoVisibilityChanged)
	v.Visibility = videocontract.Visibility_VISIBILITY_PUBLIC // the source, momentarily wrong
	e.Video.Put(v)
	searchtest.Apply(t, e, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
		VideoId:       id.String(),
		ChangedFields: []videocontract.VideoField{videocontract.VideoField_VIDEO_FIELD_TITLE},
		OccurredAt:    e.At(time.Second),
	}, e.Service.OnVideoUpdated)

	assert.False(t, e.Indexed(t, id), "the stale update did not re-index a hidden video")

	searchtest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: id.String(), Current: videocontract.Visibility_VISIBILITY_PUBLIC,
			OccurredAt: e.At(4 * time.Second),
		}, e.Service.OnVideoVisibilityChanged)
	assert.Equal(t, []uuid.UUID{id}, find(t, e, "renamed"))
	assert.Empty(t, find(t, e, "original"))
}

// An update to a field the index does not hold is ignored without a call.
func TestUnindexedUpdatesAreIgnored(t *testing.T) {
	e := searchtest.New(t)
	id := e.PublishVideo(t, uuid.NewV7(), "Thumbnails", "")

	searchtest.Apply(t, e, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
		VideoId:       id.String(),
		ChangedFields: []videocontract.VideoField{videocontract.VideoField_VIDEO_FIELD_THUMBNAIL},
	}, e.Service.OnVideoUpdated)
	assert.Equal(t, 1, e.Video.Count("GetVideos"))
}

// A deleted video stays deleted, whatever arrives after.
func TestDeletionIsTerminal(t *testing.T) {
	e := searchtest.New(t)
	id := e.PublishVideo(t, uuid.NewV7(), "Gone soon", "")

	searchtest.Apply(t, e, videocontract.SubjectDeleted, &videocontract.VideoDeleted{
		VideoId: id.String(), OccurredAt: e.At(-time.Hour),
	}, e.Service.OnVideoDeleted)
	assert.False(t, e.Indexed(t, id), "a deletion applies even when it carries an older time")

	searchtest.Apply(t, e, videocontract.SubjectPublished, &videocontract.VideoPublished{
		VideoId: id.String(), OccurredAt: e.At(time.Hour),
	}, e.Service.OnVideoPublished)
	assert.False(t, e.Indexed(t, id))
}

// The owner is asked for current values on every refresh; when it cannot
// answer, the event fails so the bus redelivers it.
func TestRefreshFailureIsRetried(t *testing.T) {
	e := searchtest.New(t)
	e.Video.Err = searchtest.ErrDown

	err := searchtest.TryApply(t, e, videocontract.SubjectPublished,
		&videocontract.VideoPublished{VideoId: uuid.NewV7().String()}, e.Service.OnVideoPublished)
	assert.Error(t, err)

	e.Users.Err = searchtest.ErrDown
	err = searchtest.TryApply(
		t,
		e,
		userscontract.SubjectChannelCreated,
		&userscontract.UsersChannelCreated{
			ChannelId: uuid.NewV7().String(),
		},
		e.Service.OnChannelCreated,
	)
	assert.Error(t, err)

	e.Playlists.Err = searchtest.ErrDown
	err = searchtest.TryApply(t, e, playlistscontract.SubjectPlaylistChanged,
		&playlistscontract.PlaylistsPlaylistChanged{
			PlaylistId: uuid.NewV7().String(),
			Visibility: playlistscontract.Visibility_VISIBILITY_PUBLIC,
		}, e.Service.OnPlaylistChanged)
	assert.Error(t, err)

	assert.Zero(t, e.Count(t, `select count(*) from search.index_state`), "nothing was recorded")
}

// Counters are signals, not facts: without engagement a video is indexed
// with none.
func TestIndexingWithoutCounters(t *testing.T) {
	e := searchtest.New(t)
	e.Engagement.Err = searchtest.ErrDown
	id := e.PublishVideo(t, uuid.NewV7(), "Counted", "")

	d, err := e.Service.GetDocument(t.Context(), id)
	require.NoError(t, err)
	assert.Zero(t, d.Views)
}

func TestMalformedEventsAreDropped(t *testing.T) {
	e := searchtest.New(t)
	searchtest.Apply(t, e, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: "junk"}, e.Service.OnVideoDeleted)
	assert.Zero(t, e.Count(t, `select count(*) from search.index_state`))
}

func TestChannels(t *testing.T) {
	e := searchtest.New(t)
	owner := uuid.NewV7()
	id := e.CreateChannel(t, owner, "@bakingwithbo", "Baking with Bo")

	assert.Equal(t, []uuid.UUID{id}, find(t, e, "baking"))
	assert.Equal(t, []uuid.UUID{id}, find(t, e, "bakingwithbo"), "the handle is indexed")

	e.Users.Put(&userscontract.Channel{
		Id: id.String(), UserId: owner.String(), Handle: "@bakingwithbo",
		Title: "Bread with Bo", Keywords: []string{"sourdough"},
	})
	searchtest.Apply(t, e, userscontract.SubjectChannelUpdated, &userscontract.UsersChannelUpdated{
		ChannelId: id.String(),
		ChangedFields: []userscontract.ChannelField{
			userscontract.ChannelField_CHANNEL_FIELD_BANNER,
		},
		OccurredAt: e.At(time.Second),
	}, e.Service.OnChannelUpdated)
	assert.Equal(t, []uuid.UUID{id}, find(t, e, "baking"), "a banner change is not indexed")

	searchtest.Apply(t, e, userscontract.SubjectChannelUpdated, &userscontract.UsersChannelUpdated{
		ChannelId:     id.String(),
		ChangedFields: []userscontract.ChannelField{userscontract.ChannelField_CHANNEL_FIELD_TITLE},
		OccurredAt:    e.At(2 * time.Second),
	}, e.Service.OnChannelUpdated)
	assert.Equal(t, []uuid.UUID{id}, find(t, e, "sourdough"))
	assert.Empty(t, find(t, e, "baking"))

	e.Users.Remove(id.String())
	searchtest.Apply(t, e, userscontract.SubjectChannelUpdated, &userscontract.UsersChannelUpdated{
		ChannelId:     id.String(),
		ChangedFields: []userscontract.ChannelField{userscontract.ChannelField_CHANNEL_FIELD_TITLE},
		OccurredAt:    e.At(3 * time.Second),
	}, e.Service.OnChannelUpdated)
	assert.False(t, e.Indexed(t, id), "a channel users no longer has is removed")
}

func TestPlaylists(t *testing.T) {
	e := searchtest.New(t)
	owner, channel := uuid.NewV7(), uuid.NewV7()
	id := e.CreatePlaylist(t, owner, channel, "Rainy day films")
	assert.Equal(t, []uuid.UUID{id}, find(t, e, "rainy"))

	changed := func(c playlistscontract.Change, v playlistscontract.Visibility, at time.Duration) {
		searchtest.Apply(t, e, playlistscontract.SubjectPlaylistChanged,
			&playlistscontract.PlaylistsPlaylistChanged{
				PlaylistId: id.String(), Change: c, Visibility: v, OccurredAt: e.At(at),
			}, e.Service.OnPlaylistChanged)
	}

	changed(
		playlistscontract.Change_CHANGE_UPDATED,
		playlistscontract.Visibility_VISIBILITY_PRIVATE,
		time.Second,
	)
	assert.False(t, e.Indexed(t, id), "made private, it is removed without a call")

	changed(playlistscontract.Change_CHANGE_UPDATED, playlistscontract.Visibility_VISIBILITY_PUBLIC,
		2*time.Second)
	assert.True(t, e.Indexed(t, id))

	changed(playlistscontract.Change_CHANGE_DELETED, playlistscontract.Visibility_VISIBILITY_PUBLIC,
		3*time.Second)
	assert.False(t, e.Indexed(t, id))
	changed(playlistscontract.Change_CHANGE_UPDATED, playlistscontract.Visibility_VISIBILITY_PUBLIC,
		4*time.Second)
	assert.False(t, e.Indexed(t, id), "deleted is terminal")

	// A playlist playlists itself reports as private, or as a system one, is
	// not indexed even if the event said public.
	private := uuid.NewV7()
	e.Playlists.Put(&playlistscontract.Playlist{
		Id: private.String(), Title: "Mine", Kind: playlistscontract.Kind_KIND_USER,
		Visibility: playlistscontract.Visibility_VISIBILITY_PRIVATE,
	})
	liked := uuid.NewV7()
	e.Playlists.Put(&playlistscontract.Playlist{
		Id: liked.String(), Title: "Liked", Kind: playlistscontract.Kind_KIND_LIKED,
		Visibility: playlistscontract.Visibility_VISIBILITY_PUBLIC,
	})
	for _, p := range []uuid.UUID{private, liked} {
		searchtest.Apply(t, e, playlistscontract.SubjectPlaylistChanged,
			&playlistscontract.PlaylistsPlaylistChanged{
				PlaylistId: p.String(), Visibility: playlistscontract.Visibility_VISIBILITY_PUBLIC,
			}, e.Service.OnPlaylistChanged)
		assert.False(t, e.Indexed(t, p))
	}
}

func TestProfileDeleted(t *testing.T) {
	e := searchtest.New(t)
	user, other := uuid.NewV7(), uuid.NewV7()
	channel := e.CreateChannel(t, user, "@doomed", "Doomed")
	video := e.PublishVideo(t, channel, "Doomed video", "")
	playlist := e.CreatePlaylist(t, user, channel, "Doomed playlist")
	otherChannel := e.CreateChannel(t, other, "@fine", "Fine doomed")
	never := uuid.NewV7()

	searchtest.Apply(t, e, userscontract.SubjectProfileDeleted, &userscontract.UsersProfileDeleted{
		UserId: user.String(), ChannelIds: []string{channel.String(), never.String()},
	}, e.Service.OnProfileDeleted)

	assert.Equal(t, []uuid.UUID{otherChannel}, find(t, e, "doomed"))
	for _, id := range []uuid.UUID{channel, video, playlist, never} {
		assert.Equal(t, 1, e.Count(t, `select count(*) from search.index_state
			where entity_id = $1 and deleted and removed`, id.String()), "%s is tombstoned", id)
	}

	// A channel event that arrives late cannot bring the channel back.
	searchtest.Apply(t, e, userscontract.SubjectChannelCreated, &userscontract.UsersChannelCreated{
		ChannelId: never.String(), OccurredAt: e.At(time.Hour),
	}, e.Service.OnChannelCreated)
	assert.False(t, e.Indexed(t, never))
}

// A redelivered event is dropped by outbox.On.
func TestConsumersAreIdempotent(t *testing.T) {
	e := searchtest.New(t)
	id := e.PublishVideo(t, uuid.NewV7(), "Once only", "")

	h := outbox.On(e.Service.Outbox(), e.DB.DB, "search.video-visibility-changed",
		e.Service.OnVideoVisibilityChanged)
	msg := e.Message(
		t,
		videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: id.String(), Current: videocontract.Visibility_VISIBILITY_PUBLIC,
			OccurredAt: e.At(time.Second),
		},
	)
	require.NoError(t, h(context.Background(), msg))
	require.NoError(t, h(context.Background(), msg))

	assert.Equal(t, 1, e.Count(t, `select count(*) from search.processed_events`))
	assert.Equal(t, 2, e.Video.Count("GetVideos"), "the second delivery did nothing")
}

func TestEventDatabaseFailures(t *testing.T) {
	e := searchtest.New(t)
	tx, err := e.DB.Begin()
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	msg := e.Message(t, "x", &videocontract.VideoDeleted{})

	id := uuid.NewV7().String()
	assert.Error(t, e.Service.OnVideoDeleted(t.Context(), tx, msg,
		&videocontract.VideoDeleted{VideoId: id}))
	assert.Error(t, e.Service.OnVideoVisibilityChanged(t.Context(), tx, msg,
		&videocontract.VideoVisibilityChanged{VideoId: id}))
	assert.Error(t, e.Service.OnVideoPublished(t.Context(), tx, msg,
		&videocontract.VideoPublished{VideoId: id}))
	assert.Error(t, e.Service.OnProfileDeleted(t.Context(), tx, msg,
		&userscontract.UsersProfileDeleted{UserId: id}))
}
