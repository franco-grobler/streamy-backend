package services_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/playlists"
	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/internal/playlists/playliststest"
	"github.com/franco-grobler/streamy-backend/internal/playlists/services"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

func ptr[T any](v T) *T { return &v }

func create(
	t *testing.T,
	e *playliststest.Env,
	owner uuid.UUID,
	vis models.Visibility,
) *models.Playlist {
	t.Helper()

	p, err := e.Service.CreatePlaylist(t.Context(), owner, models.NewPlaylist{
		Title: "Mix", Description: "songs", Visibility: vis,
	})
	require.NoError(t, err)

	return p
}

func changes(t *testing.T, e *playliststest.Env) []*playlistscontract.PlaylistsPlaylistChanged {
	t.Helper()

	var out []*playlistscontract.PlaylistsPlaylistChanged
	for _, ev := range e.Events(t, playlistscontract.SubjectPlaylistChanged) {
		var c playlistscontract.PlaylistsPlaylistChanged
		playliststest.Decode(t, ev, &c)
		out = append(out, &c)
	}

	return out
}

func TestNewRequiresDependencies(t *testing.T) {
	_, err := services.New(nil, services.Ports{}, playlists.Config{})
	assert.Error(t, err)
}

func TestContractMappings(t *testing.T) {
	assert.Equal(t, playlistscontract.Visibility_VISIBILITY_PUBLIC,
		services.ContractVisibility(models.VisibilityPublic))
	assert.Equal(t, playlistscontract.Visibility_VISIBILITY_UNLISTED,
		services.ContractVisibility(models.VisibilityUnlisted))
	assert.Equal(t, playlistscontract.Visibility_VISIBILITY_PRIVATE,
		services.ContractVisibility(models.VisibilityPrivate))
	assert.Equal(t, playlistscontract.Visibility_VISIBILITY_UNSPECIFIED,
		services.ContractVisibility("odd"))

	assert.Equal(t, playlistscontract.Kind_KIND_USER, services.ContractKind(models.KindUser))
	assert.Equal(t, playlistscontract.Kind_KIND_WATCH_LATER,
		services.ContractKind(models.KindWatchLater))
	assert.Equal(t, playlistscontract.Kind_KIND_LIKED, services.ContractKind(models.KindLiked))
	assert.Equal(t, playlistscontract.Kind_KIND_UNSPECIFIED, services.ContractKind("odd"))
}

func TestCreatePlaylist(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	channel := e.Users.Give(owner)

	p := create(t, e, owner, "")
	assert.Equal(t, models.KindUser, p.Kind)
	assert.Equal(t, models.VisibilityPrivate, p.Visibility, "private unless asked otherwise")
	require.NotNil(t, p.ChannelID)
	assert.Equal(t, channel, *p.ChannelID, "attributed to the owner's channel")
	assert.Equal(t, e.Clock.Now(), p.CreatedAt)

	got, err := e.Service.GetPlaylist(t.Context(), p.ID, &owner)
	require.NoError(t, err)
	assert.Equal(t, p.Title, got.Title)
	assert.Equal(t, "songs", got.Description)

	evs := changes(t, e)
	require.Len(t, evs, 1)
	assert.Equal(t, playlistscontract.Change_CHANGE_CREATED, evs[0].GetChange())
	assert.Equal(t, p.ID.String(), evs[0].GetPlaylistId())
	assert.Equal(t, owner.String(), evs[0].GetOwnerId())
	assert.Equal(t, playlistscontract.Visibility_VISIBILITY_PRIVATE, evs[0].GetVisibility())
	assert.True(t, evs[0].GetOccurredAt().AsTime().Equal(e.Clock.Now()))
}

// A users module that cannot answer leaves the playlist unattributed rather
// than failing its creation, and so does an owner without a channel.
func TestCreateDegradesWithoutUsers(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()

	p := create(t, e, owner, models.VisibilityPublic)
	assert.Nil(t, p.ChannelID, "no channel")

	e.Users.ForUserErr = playliststest.ErrDown
	e.Users.Give(owner)
	p = create(t, e, owner, models.VisibilityPublic)
	assert.Nil(t, p.ChannelID, "users down")
}

func TestGetPlaylistVisibility(t *testing.T) {
	e := playliststest.New(t)
	owner, stranger := uuid.NewV7(), uuid.NewV7()

	private := create(t, e, owner, models.VisibilityPrivate)
	unlisted := create(t, e, owner, models.VisibilityUnlisted)

	_, err := e.Service.GetPlaylist(t.Context(), private.ID, &stranger)
	assert.ErrorIs(t, err, models.ErrNotFound, "private is absent to others")
	_, err = e.Service.GetPlaylist(t.Context(), private.ID, nil)
	assert.ErrorIs(t, err, models.ErrNotFound)
	_, err = e.Service.GetPlaylist(t.Context(), private.ID, &owner)
	assert.NoError(t, err)

	_, err = e.Service.GetPlaylist(t.Context(), unlisted.ID, nil)
	assert.NoError(t, err, "unlisted is visible to anyone with the id")

	_, err = e.Service.GetPlaylist(t.Context(), uuid.NewV7(), &owner)
	assert.ErrorIs(t, err, models.ErrNotFound)
}

func TestThumbnails(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p := create(t, e, owner, models.VisibilityPublic)

	got, err := e.Service.GetPlaylist(t.Context(), p.ID, nil)
	require.NoError(t, err)
	assert.Empty(t, got.ThumbnailURL, "an empty playlist has none, and asks nobody")
	assert.Zero(t, e.Video.Count("GetVideos"))

	private := e.Video.Publish(owner)
	e.Video.SetVisibility(private, videocontract.Visibility_VISIBILITY_PRIVATE)
	public := e.Video.Publish(owner)
	for _, v := range []uuid.UUID{private, public} {
		_, err := e.Service.AddItem(t.Context(), p.ID, owner, v)
		require.NoError(t, err)
	}

	got, err = e.Service.GetPlaylist(t.Context(), p.ID, nil)
	require.NoError(t, err)
	assert.Empty(t, got.ThumbnailURL,
		"the first item is private, so it lends no thumbnail to an audience that cannot see it")

	// Once the projection knows the first is private, the next one is used.
	playliststest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: private.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
		}, e.Service.OnVideoVisibilityChanged)
	got, err = e.Service.GetPlaylist(t.Context(), p.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, "https://img.test/"+public.String()+".jpg", got.ThumbnailURL)

	e.Video.GetErr = playliststest.ErrDown
	got, err = e.Service.GetPlaylist(t.Context(), p.ID, nil)
	require.NoError(t, err, "video being down degrades to no thumbnail")
	assert.Empty(t, got.ThumbnailURL)
}

func TestListOwnPlaylists(t *testing.T) {
	e := playliststest.New(t)
	owner, other := uuid.NewV7(), uuid.NewV7()

	var made []*models.Playlist
	for range 3 {
		made = append(made, create(t, e, owner, models.VisibilityPrivate))
	}
	create(t, e, other, models.VisibilityPublic)
	_, err := e.Service.SystemPlaylist(t.Context(), owner, models.KindWatchLater)
	require.NoError(t, err)

	page, more, err := e.Service.ListPlaylists(
		t.Context(),
		models.PlaylistFilter{Owner: &owner, Limit: 2},
	)
	require.NoError(t, err)
	require.Len(t, page, 2)
	assert.True(t, more)
	assert.Equal(t, models.KindWatchLater, page[0].Kind, "newest first, system ones included")
	assert.Equal(t, made[2].ID, page[1].ID)

	rest, more, err := e.Service.ListPlaylists(t.Context(),
		models.PlaylistFilter{Owner: &owner, After: &page[1].ID, Limit: 2})
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, rest, 2)
	assert.Equal(t, made[1].ID, rest[0].ID)
	assert.Equal(t, made[0].ID, rest[1].ID)

	all, _, err := e.Service.ListPlaylists(t.Context(), models.PlaylistFilter{Owner: &owner})
	require.NoError(t, err)
	assert.Len(t, all, 4, "the default limit applies when none is given")

	none, _, err := e.Service.ListPlaylists(t.Context(), models.PlaylistFilter{})
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestListChannelPlaylists(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()

	// Made before the owner had a channel, so only users can say it is theirs.
	early := create(t, e, owner, models.VisibilityPublic)
	channel := e.Users.Give(owner)
	attributed := create(t, e, owner, models.VisibilityPublic)
	create(t, e, owner, models.VisibilityPrivate)
	create(t, e, owner, models.VisibilityUnlisted)
	create(t, e, uuid.NewV7(), models.VisibilityPublic)
	_, err := e.Service.SystemPlaylist(t.Context(), owner, models.KindLiked)
	require.NoError(t, err)

	page, more, err := e.Service.ListPlaylists(
		t.Context(),
		models.PlaylistFilter{Channel: &channel},
	)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, page, 2, "public user playlists only")
	assert.Equal(t, attributed.ID, page[0].ID)
	assert.Equal(t, early.ID, page[1].ID)
	for _, p := range page {
		require.NotNil(t, p.ChannelID)
		assert.Equal(t, channel, *p.ChannelID)
	}

	e.Users.ChannelsErr = playliststest.ErrDown
	page, _, err = e.Service.ListPlaylists(t.Context(), models.PlaylistFilter{Channel: &channel})
	require.NoError(t, err, "users being down degrades to the attributed playlists")
	require.Len(t, page, 1)
	assert.Equal(t, attributed.ID, page[0].ID)

	unknown := uuid.NewV7()
	e.Users.ChannelsErr = nil
	page, _, err = e.Service.ListPlaylists(t.Context(), models.PlaylistFilter{Channel: &unknown})
	require.NoError(t, err)
	assert.Empty(t, page)
}

func TestUpdatePlaylist(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p := create(t, e, owner, models.VisibilityPrivate)
	e.Clock.Advance(time.Second)

	got, err := e.Service.UpdatePlaylist(t.Context(), p.ID, owner, models.PlaylistPatch{
		Title: ptr("Renamed"), Description: ptr(""), Visibility: ptr(models.VisibilityUnlisted),
	})
	require.NoError(t, err)
	assert.Equal(t, "Renamed", got.Title)
	assert.Empty(t, got.Description)
	assert.Equal(t, models.VisibilityUnlisted, got.Visibility)
	assert.True(t, got.UpdatedAt.After(got.CreatedAt))

	again, err := e.Service.UpdatePlaylist(t.Context(), p.ID, owner,
		models.PlaylistPatch{Title: ptr("Renamed")})
	require.NoError(t, err)
	assert.Equal(t, got.UpdatedAt, again.UpdatedAt, "a change to nothing is not a change")

	evs := changes(t, e)
	require.Len(t, evs, 2, "created, then one update; the no-op published nothing")
	assert.Equal(t, playlistscontract.Change_CHANGE_UPDATED, evs[1].GetChange())
	assert.Equal(t, playlistscontract.Visibility_VISIBILITY_UNLISTED, evs[1].GetVisibility())
}

// A playlist made public after its owner created a channel picks the channel
// up then.
func TestUpdateAttributesWhenMadePublic(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p := create(t, e, owner, models.VisibilityPrivate)
	require.Nil(t, p.ChannelID)

	channel := e.Users.Give(owner)
	got, err := e.Service.UpdatePlaylist(t.Context(), p.ID, owner,
		models.PlaylistPatch{Visibility: ptr(models.VisibilityPublic)})
	require.NoError(t, err)
	require.NotNil(t, got.ChannelID)
	assert.Equal(t, channel, *got.ChannelID)
}

func TestUpdateRefusals(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p := create(t, e, owner, models.VisibilityPrivate)

	_, err := e.Service.UpdatePlaylist(t.Context(), p.ID, uuid.NewV7(),
		models.PlaylistPatch{Title: ptr("x")})
	assert.ErrorIs(t, err, models.ErrForbidden)

	_, err = e.Service.UpdatePlaylist(t.Context(), uuid.NewV7(), owner,
		models.PlaylistPatch{Title: ptr("x")})
	assert.ErrorIs(t, err, models.ErrNotFound)

	later, err := e.Service.SystemPlaylist(t.Context(), owner, models.KindWatchLater)
	require.NoError(t, err)

	var conflict *models.ConflictError
	_, err = e.Service.UpdatePlaylist(t.Context(), later.ID, owner,
		models.PlaylistPatch{Title: ptr("Mine")})
	assert.ErrorAs(t, err, &conflict)
	_, err = e.Service.UpdatePlaylist(t.Context(), later.ID, owner,
		models.PlaylistPatch{Visibility: ptr(models.VisibilityPublic)})
	assert.ErrorAs(t, err, &conflict)

	got, err := e.Service.UpdatePlaylist(t.Context(), later.ID, owner, models.PlaylistPatch{
		Title: ptr("Watch later"), Description: ptr("for the train"),
		Visibility: ptr(models.VisibilityPrivate),
	})
	require.NoError(t, err, "its own title and visibility, and a new description, are fine")
	assert.Equal(t, "for the train", got.Description)
	assert.Len(t, changes(t, e), 1, "system playlist changes are not published")
}

func TestDeletePlaylist(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p := create(t, e, owner, models.VisibilityPublic)
	video := e.Video.Publish(owner)
	_, err := e.Service.AddItem(t.Context(), p.ID, owner, video)
	require.NoError(t, err)

	assert.ErrorIs(
		t,
		e.Service.DeletePlaylist(t.Context(), p.ID, uuid.NewV7()),
		models.ErrForbidden,
	)
	require.NoError(t, e.Service.DeletePlaylist(t.Context(), p.ID, owner))
	assert.ErrorIs(t, e.Service.DeletePlaylist(t.Context(), p.ID, owner), models.ErrNotFound)
	assert.Zero(t, e.Count(t, `select count(*) from playlist.items`), "items go with it")

	evs := changes(t, e)
	require.Len(t, evs, 2)
	assert.Equal(t, playlistscontract.Change_CHANGE_DELETED, evs[1].GetChange())

	liked, err := e.Service.SystemPlaylist(t.Context(), owner, models.KindLiked)
	require.NoError(t, err)
	var conflict *models.ConflictError
	assert.ErrorAs(t, e.Service.DeletePlaylist(t.Context(), liked.ID, owner), &conflict)
}

func TestSystemPlaylist(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()

	first, err := e.Service.SystemPlaylist(t.Context(), owner, models.KindWatchLater)
	require.NoError(t, err)
	assert.Equal(t, "Watch later", first.Title)
	assert.Equal(t, models.VisibilityPrivate, first.Visibility)

	again, err := e.Service.SystemPlaylist(t.Context(), owner, models.KindWatchLater)
	require.NoError(t, err)
	assert.Equal(t, first.ID, again.ID, "created once")

	liked, err := e.Service.SystemPlaylist(t.Context(), owner, models.KindLiked)
	require.NoError(t, err)
	assert.Equal(t, "Liked videos", liked.Title)
	assert.NotEqual(t, first.ID, liked.ID)

	_, err = e.Service.SystemPlaylist(t.Context(), owner, models.KindUser)
	assert.Error(t, err)
	assert.Empty(t, changes(t, e))
}

// Concurrent first uses of a system playlist agree on one row.
func TestSystemPlaylistIsCreatedOnce(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()

	ids := make(chan uuid.UUID, 8)
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			p, err := e.Service.SystemPlaylist(context.Background(), owner, models.KindWatchLater)
			if err != nil {
				errs <- err
				ids <- uuid.Nil()
				return
			}
			errs <- nil
			ids <- p.ID
		}()
	}

	var first uuid.UUID
	for i := range 8 {
		require.NoError(t, <-errs)
		id := <-ids
		if i == 0 {
			first = id
		}
		assert.Equal(t, first, id)
	}
	assert.Equal(t, 1, e.Count(t, `select count(*) from playlist.playlists`))
}

func TestGetPlaylistsByID(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	a := create(t, e, owner, models.VisibilityPublic)
	b := create(t, e, owner, models.VisibilityPrivate)

	none, err := e.Service.GetPlaylistsByID(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, none)

	got, err := e.Service.GetPlaylistsByID(t.Context(), []uuid.UUID{a.ID, b.ID, uuid.NewV7()})
	require.NoError(t, err)
	require.Len(t, got, 2)
}

// Database failures surface as errors rather than as empty answers.
func TestDatabaseFailures(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p := create(t, e, owner, models.VisibilityPublic)
	video := e.Video.Publish(owner)
	_, err := e.Service.AddItem(t.Context(), p.ID, owner, video)
	require.NoError(t, err)
	require.NoError(t, e.DB.Close())

	ctx := t.Context()
	_, _, err = e.Service.ListPlaylists(ctx, models.PlaylistFilter{Owner: &owner})
	assert.Error(t, err)
	_, _, err = e.Service.ListPlaylists(ctx, models.PlaylistFilter{Channel: &owner})
	assert.Error(t, err)
	_, err = e.Service.CreatePlaylist(ctx, owner, models.NewPlaylist{Title: "x"})
	assert.Error(t, err)
	_, err = e.Service.GetPlaylist(ctx, p.ID, &owner)
	assert.Error(t, err)
	_, err = e.Service.GetPlaylistsByID(ctx, []uuid.UUID{p.ID})
	assert.Error(t, err)
	_, err = e.Service.UpdatePlaylist(ctx, p.ID, owner, models.PlaylistPatch{Title: ptr("y")})
	assert.Error(t, err)
	assert.Error(t, e.Service.DeletePlaylist(ctx, p.ID, owner))
	_, err = e.Service.SystemPlaylist(ctx, owner, models.KindLiked)
	assert.Error(t, err)
	_, err = e.Service.ListItems(ctx, p, &owner, nil, 10)
	assert.Error(t, err)
	_, err = e.Service.AddItem(ctx, p.ID, owner, video)
	assert.Error(t, err)
	_, err = e.Service.MoveItem(ctx, p.ID, owner, uuid.NewV7(), nil)
	assert.Error(t, err)
	assert.Error(t, e.Service.RemoveItem(ctx, p.ID, owner, uuid.NewV7()))
	_, err = e.Service.SaveForLater(ctx, owner, video)
	assert.Error(t, err)
	assert.Error(t, e.Service.RemoveFromWatchLater(ctx, owner, video))
}
