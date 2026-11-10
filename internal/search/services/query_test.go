package services_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/internal/search/searchtest"
	"github.com/franco-grobler/streamy-backend/internal/search/services"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

func ptr[T any](v T) *T { return &v }

// publishAt publishes a video with a set duration at a time offset.
func publishAt(
	t *testing.T,
	e *searchtest.Env,
	title string,
	duration int32,
	at time.Duration,
) uuid.UUID {
	t.Helper()

	e.Clock.Advance(at)
	defer e.Clock.Advance(-at)

	id := e.PublishVideo(t, uuid.NewV7(), title, "")
	v := e.Video.Get(id.String())
	v.DurationSeconds = duration
	e.Video.Put(v)
	searchtest.Apply(t, e, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
		VideoId:       id.String(),
		ChangedFields: []videocontract.VideoField{videocontract.VideoField_VIDEO_FIELD_DURATION},
		OccurredAt:    e.At(time.Millisecond),
	}, e.Service.OnVideoUpdated)

	return id
}

func TestFilters(t *testing.T) {
	e := searchtest.New(t)
	short := publishAt(t, e, "Cooking pasta", 30, -48*time.Hour)
	long := publishAt(t, e, "Cooking risotto", 1200, 0)
	channel := e.CreateChannel(t, uuid.NewV7(), "@cooking", "Cooking school")
	playlist := e.CreatePlaylist(t, uuid.NewV7(), channel, "Cooking basics")
	now := e.Clock.Now()

	assert.ElementsMatch(t, []uuid.UUID{short, long, channel, playlist},
		ids(t, e, models.Query{Text: "cooking"}))
	assert.Equal(t, []uuid.UUID{channel},
		ids(t, e, models.Query{Text: "cooking", Types: []models.EntityType{models.TypeChannel}}))
	assert.ElementsMatch(t, []uuid.UUID{channel, playlist}, ids(t, e, models.Query{
		Text: "cooking", Types: []models.EntityType{models.TypeChannel, models.TypePlaylist},
	}))

	assert.Equal(t, []uuid.UUID{long},
		ids(t, e, models.Query{Text: "cooking", MinDuration: ptr(int32(60))}),
		"a video filter restricts results to videos")
	assert.Equal(t, []uuid.UUID{short},
		ids(t, e, models.Query{Text: "cooking", MaxDuration: ptr(int32(60))}))
	assert.Equal(t, []uuid.UUID{long},
		ids(t, e, models.Query{Text: "cooking", UploadedAfter: ptr(now.Add(-time.Hour))}))
	assert.Equal(t, []uuid.UUID{short},
		ids(t, e, models.Query{Text: "cooking", UploadedBefore: ptr(now.Add(-time.Hour))}))

	// No contract carries captions or resolution, so no document has them:
	// asking for them finds nothing, and excluding them excludes nothing.
	assert.Empty(t, ids(t, e, models.Query{Text: "cooking", HasCaptions: ptr(true)}))
	assert.ElementsMatch(t, []uuid.UUID{short, long},
		ids(t, e, models.Query{Text: "cooking", HasCaptions: ptr(false)}))
	assert.Empty(t, ids(t, e, models.Query{Text: "cooking", MinResolution: ptr(int32(720))}))
}

func TestSortsAndPages(t *testing.T) {
	e := searchtest.New(t)
	var made []uuid.UUID
	for i := range 5 {
		id := publishAt(t, e, "Guitar lesson", 60, time.Duration(i)*time.Hour)
		e.Engagement.Set(id.String(), int64(10*(5-i)), int64(i))
		made = append(made, id)
	}
	// Re-index so the counters are captured.
	for _, id := range made {
		searchtest.Apply(t, e, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
			VideoId:       id.String(),
			ChangedFields: []videocontract.VideoField{videocontract.VideoField_VIDEO_FIELD_TITLE},
			OccurredAt:    e.At(10 * time.Hour),
		}, e.Service.OnVideoUpdated)
	}

	reverse := []uuid.UUID{made[4], made[3], made[2], made[1], made[0]}
	assert.Equal(t, reverse, ids(t, e, models.Query{Text: "guitar", Sort: models.SortDate}),
		"newest first")
	assert.Equal(t, made, ids(t, e, models.Query{Text: "guitar", Sort: models.SortViews}))
	assert.Equal(t, reverse, ids(t, e, models.Query{Text: "guitar", Sort: models.SortRating}))

	for _, sort := range []models.Sort{
		models.SortRelevance, models.SortDate, models.SortViews, models.SortRating, "",
	} {
		var (
			walked []uuid.UUID
			after  *models.Cursor
		)
		for range 4 {
			res, err := e.Service.Search(t.Context(),
				models.Query{Text: "guitar", Sort: sort, Limit: 2, After: after}, nil)
			require.NoError(t, err)
			for _, r := range res.Items {
				walked = append(walked, r.ID)
			}
			if res.Next == nil {
				break
			}
			after = res.Next
		}
		assert.ElementsMatch(t, made, walked, "sort %q pages through everything once", sort)
		assert.Len(t, walked, 5)
	}

	_, err := e.Service.Search(t.Context(), models.Query{
		Text:  "guitar",
		Sort:  models.SortViews,
		After: &models.Cursor{Key: "1.5", ID: made[0].String()},
	}, nil)
	assert.ErrorIs(t, err, services.ErrBadCursor)
	_, err = e.Service.Search(t.Context(), models.Query{
		Text: "guitar", After: &models.Cursor{Key: "NaN", ID: made[0].String()},
	}, nil)
	assert.ErrorIs(t, err, services.ErrBadCursor)

	capped, err := e.Service.QueryHits(t.Context(), models.Query{Text: "guitar", Limit: 1000})
	require.NoError(t, err)
	assert.Len(t, capped.Hits, 5)
}

func TestCursors(t *testing.T) {
	c := &models.Cursor{Key: "0.5", ID: uuid.NewV7().String()}
	got, err := services.DecodeCursor(services.EncodeCursor(c))
	require.NoError(t, err)
	assert.Equal(t, c, got)

	for _, bad := range []string{
		"!!", "bm90IGpzb24", services.EncodeCursor(&models.Cursor{ID: c.ID}),
		services.EncodeCursor(&models.Cursor{Key: "1", ID: "junk"}),
	} {
		_, err := services.DecodeCursor(bad)
		assert.ErrorIs(t, err, services.ErrBadCursor, bad)
	}
}

// A page is hydrated with four batched calls at most, whatever it holds.
func TestHydration(t *testing.T) {
	e := searchtest.New(t)
	owner := uuid.NewV7()
	channel := e.CreateChannel(t, owner, "@trains", "Trains daily")
	var videos []uuid.UUID
	for range 6 {
		videos = append(videos, e.PublishVideo(t, channel, "Steam trains", "on the line"))
	}
	e.Engagement.Set(videos[0].String(), 99, 7)
	playlist := e.CreatePlaylist(t, owner, channel, "Best trains")

	before := map[string]int{
		"GetVideos": e.Video.Count("GetVideos"), "GetChannels": e.Users.Count("GetChannels"),
		"GetPlaylists":  e.Playlists.Count("GetPlaylists"),
		"GetVideoStats": e.Engagement.Count("GetVideoStats"),
	}

	res, err := e.Service.Search(t.Context(), models.Query{Text: "trains"}, nil)
	require.NoError(t, err)
	require.Len(t, res.Items, 8)
	assert.Empty(t, res.Degraded)

	assert.Equal(t, before["GetVideos"]+1, e.Video.Count("GetVideos"))
	assert.Equal(t, before["GetChannels"]+1, e.Users.Count("GetChannels"))
	assert.Equal(t, before["GetPlaylists"]+1, e.Playlists.Count("GetPlaylists"))
	assert.Equal(t, before["GetVideoStats"]+1, e.Engagement.Count("GetVideoStats"))

	for _, r := range res.Items {
		switch r.Type {
		case models.TypeVideo:
			require.NotNil(t, r.Video)
			assert.Equal(t, "Trains daily", r.ChannelTitle)
			require.NotNil(t, r.Stats)
			if r.ID == videos[0] {
				assert.Equal(t, int64(99), r.Stats.GetViews())
			}
		case models.TypeChannel:
			require.NotNil(t, r.Channel)
			assert.Equal(t, "@trains", r.Channel.GetHandle())
		case models.TypePlaylist:
			assert.Equal(t, playlist, r.ID)
			require.NotNil(t, r.Playlist)
			assert.Equal(t, "Trains daily", r.ChannelTitle)
		}
	}
}

// When a provider cannot answer, results are served from what the index
// holds and the provider is reported as degraded.
func TestHydrationDegrades(t *testing.T) {
	e := searchtest.New(t)
	owner := uuid.NewV7()
	channel := e.CreateChannel(t, owner, "@ferries", "Ferries")
	video := e.PublishVideo(t, channel, "Ferries at dawn", "")
	e.CreatePlaylist(t, owner, channel, "Ferries")

	e.Video.Err = searchtest.ErrDown
	e.Users.Err = searchtest.ErrDown
	e.Playlists.Err = searchtest.ErrDown
	e.Engagement.Err = searchtest.ErrDown

	res, err := e.Service.Search(t.Context(), models.Query{Text: "ferries"}, nil)
	require.NoError(t, err)
	assert.Len(t, res.Items, 3, "nothing dropped: the index only holds public documents")
	assert.Equal(t, []string{"video", "users", "playlists", "engagement"}, res.Degraded)

	for _, r := range res.Items {
		assert.Nil(t, r.Video)
		assert.Nil(t, r.Channel)
		assert.Nil(t, r.Playlist)
		assert.NotEmpty(t, r.Title, "the index's own title stands in")
		if r.Type == models.TypeVideo {
			assert.Equal(t, video, r.ID)
		}
	}
}

// Channels and playlists their owners no longer report as visible are
// dropped too.
func TestBackstopForChannelsAndPlaylists(t *testing.T) {
	e := searchtest.New(t)
	owner := uuid.NewV7()
	channel := e.CreateChannel(t, owner, "@lanterns", "Lanterns")
	playlist := e.CreatePlaylist(t, owner, channel, "Lanterns")

	e.Users.Remove(channel.String())
	e.Playlists.Put(&playlistscontract.Playlist{
		Id: playlist.String(), Visibility: playlistscontract.Visibility_VISIBILITY_PRIVATE,
	})

	assert.Empty(t, find(t, e, "lanterns"))
}

// Typing a handle puts the channel holding it first.
func TestHandleQueries(t *testing.T) {
	e := searchtest.New(t)
	owner := uuid.NewV7()
	channel := e.CreateChannel(t, owner, "@kites", "Kite flying")
	for range 3 {
		e.PublishVideo(t, channel, "kites kites kites", "@kites kites")
	}

	got := find(t, e, "@kites")
	require.NotEmpty(t, got)
	assert.Equal(t, channel, got[0])
	assert.Len(t, got, 4, "the channel once, not twice")

	// A handle whose channel text ranking misses entirely is still found.
	other := e.CreateChannel(t, uuid.NewV7(), "@zq", "Untitled")
	assert.Equal(t, []uuid.UUID{other}, find(t, e, "@zq"))

	assert.Empty(t, find(t, e, "@nobody"))
	assert.NotContains(t, ids(t, e, models.Query{
		Text: "@kites", Types: []models.EntityType{models.TypeVideo},
	}), channel, "only when channels are asked for")

	calls := e.Users.Count("GetChannelByHandle")
	_, err := e.Service.Search(t.Context(), models.Query{
		Text: "@kites", After: &models.Cursor{Key: "1", ID: channel.String()},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, calls, e.Users.Count("GetChannelByHandle"), "only on the first page")

	// A handle naming a video's id is not a channel, and is not surfaced.
	video := e.PublishVideo(t, channel, "Plain", "")
	e.Users.Put(&userscontract.Channel{Id: video.String(), Handle: "@impostor"})
	assert.NotContains(t, find(t, e, "@impostor"), video)

	e.Users.Err = searchtest.ErrDown
	_, err = e.Service.Search(t.Context(), models.Query{Text: "@kites"}, nil)
	require.NoError(t, err, "users being down serves the ranked hits")
}

func TestSuggest(t *testing.T) {
	e := searchtest.New(t)
	e.PublishVideo(t, uuid.NewV7(), "Piano for beginners", "")
	e.PublishVideo(t, uuid.NewV7(), "Piano concerto", "")
	for _, q := range []string{
		"piano", "piano", "piano", "Piano  Concerto", "piano concerto",
		"piano tuning", "pi_no",
	} {
		_, err := e.Service.Search(t.Context(), models.Query{Text: q}, nil)
		require.NoError(t, err)
	}

	got, err := e.Service.Suggest(t.Context(), "PI", 0, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"piano", "piano concerto"}, got.Terms,
		"most searched first; normalised; a query that found nothing is not offered")
	assert.False(t, got.Personalised)
	assert.Zero(t, e.Recommendations.Count("RankSuggestions"), "anonymous callers are not ranked")

	got, err = e.Service.Suggest(t.Context(), "pi_", 10, nil)
	require.NoError(t, err)
	assert.Empty(t, got.Terms, "LIKE wildcards in the prefix are literal")

	got, err = e.Service.Suggest(t.Context(), "   ", 10, nil)
	require.NoError(t, err)
	assert.Empty(t, got.Terms)

	got, err = e.Service.Suggest(t.Context(), "piano", 1, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"piano"}, got.Terms)

	viewer := uuid.NewV7()
	got, err = e.Service.Suggest(t.Context(), "pi", 10, &viewer)
	require.NoError(t, err)
	assert.Equal(t, []string{"piano concerto", "piano"}, got.Terms, "reordered for the viewer")
	assert.True(t, got.Personalised)
	assert.Equal(t, []string{viewer.String()}, e.Recommendations.Viewers)

	got, err = e.Service.Suggest(t.Context(), "piano c", 10, &viewer)
	require.NoError(t, err)
	assert.False(t, got.Personalised, "a single completion is not worth a call")
	assert.Equal(t, 1, e.Recommendations.Count("RankSuggestions"))
}

// A ranking that fails, is late, or answers with other terms degrades to the
// local order, never to an error or a slow response.
func TestSuggestFallsBack(t *testing.T) {
	e := searchtest.New(t)
	e.PublishVideo(t, uuid.NewV7(), "Chess openings", "")
	e.PublishVideo(t, uuid.NewV7(), "Chess endgames", "")
	for _, q := range []string{"chess openings", "chess openings", "chess endgames"} {
		_, err := e.Service.Search(t.Context(), models.Query{Text: q}, nil)
		require.NoError(t, err)
	}
	viewer := uuid.NewV7()
	local := []string{"chess openings", "chess endgames"}

	e.Recommendations.Err = errors.New("down")
	got, err := e.Service.Suggest(t.Context(), "ch", 10, &viewer)
	require.NoError(t, err)
	assert.Equal(t, local, got.Terms)
	assert.False(t, got.Personalised)

	e.Recommendations.Err = nil
	e.Recommendations.Delay = time.Second
	start := time.Now()
	got, err = e.Service.Suggest(t.Context(), "ch", 10, &viewer)
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 500*time.Millisecond, "the deadline holds")
	assert.Equal(t, local, got.Terms)
	assert.False(t, got.Personalised)

	e.Recommendations.Delay = 0
	e.Recommendations.Rank = func([]string) []string { return []string{"chess openings", "other"} }
	got, err = e.Service.Suggest(t.Context(), "ch", 10, &viewer)
	require.NoError(t, err)
	assert.Equal(t, local, got.Terms, "an answer with different terms is not used")
	assert.False(t, got.Personalised)
}

func TestNormalise(t *testing.T) {
	assert.Equal(t, "red panda", services.Normalise("  Red\tPANDA "))
	assert.Empty(t, services.Normalise(" \n "))
}

func TestQueryDatabaseFailures(t *testing.T) {
	e := searchtest.New(t)
	require.NoError(t, e.DB.Close())

	_, err := e.Service.Search(t.Context(), models.Query{Text: "x"}, nil)
	assert.Error(t, err)
	_, err = e.Service.Suggest(t.Context(), "x", 1, nil)
	assert.Error(t, err)
	_, err = e.Service.GetDocument(t.Context(), uuid.NewV7())
	assert.Error(t, err)
	_, err = e.Service.Reindex(t.Context(), nil, nil)
	assert.Error(t, err)
	_, err = e.Service.ReindexOnce(t.Context())
	assert.Error(t, err)
}

// flag marks an indexed video age-restricted, as video.updated reports it.
func flag(t *testing.T, e *searchtest.Env, id uuid.UUID) {
	t.Helper()

	v := e.Video.Get(id.String())
	v.AgeRestricted = true
	e.Video.Put(v)
	searchtest.Apply(t, e, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
		VideoId: id.String(),
		ChangedFields: []videocontract.VideoField{
			videocontract.VideoField_VIDEO_FIELD_AGE_RESTRICTED,
		},
		AgeRestricted: true,
		OccurredAt:    e.At(time.Millisecond),
	}, e.Service.OnVideoUpdated)
}

func TestSearchAppliesRestrictedMode(t *testing.T) {
	e := searchtest.New(t)
	owner := uuid.NewV7()
	mine := e.CreateChannel(t, owner, "@owner", "Owner")
	flagged := e.PublishVideo(t, mine, "Cats unfiltered", "")
	flag(t, e, flagged)
	plain := e.PublishVideo(t, uuid.NewV7(), "Cats", "")
	restricted, open := uuid.NewV7(), uuid.NewV7()
	e.Users.Restrict(restricted)
	e.Users.Restrict(owner)

	d, err := e.Service.GetDocument(t.Context(), flagged)
	require.NoError(t, err)
	assert.True(t, d.AgeRestricted, "indexed from video.updated")

	search := func(viewer *uuid.UUID, q models.Query) []uuid.UUID {
		t.Helper()
		res, err := e.Service.Search(t.Context(), q, viewer)
		require.NoError(t, err)
		out := make([]uuid.UUID, len(res.Items))
		for i, r := range res.Items {
			out[i] = r.ID
		}
		return out
	}
	cats := models.Query{Text: "cats", Types: []models.EntityType{models.TypeVideo}}
	both := []uuid.UUID{flagged, plain}

	assert.ElementsMatch(t, both, search(nil, cats), "anonymous searches are not filtered")
	assert.Zero(t, e.Users.Count("GetViewerPreferences"), "and ask users nothing")

	assert.ElementsMatch(t, both, search(&open, cats))
	assert.Equal(t, 1, e.Users.Count("GetViewerPreferences"))
	assert.Zero(t, e.Users.Count("GetChannelForUser"), "nothing to exempt")

	assert.Equal(t, []uuid.UUID{plain}, search(&restricted, cats))
	assert.ElementsMatch(t, both, search(&owner, cats),
		"a viewer still finds their own channel's videos")

	page := cats
	page.Limit = 1
	got := search(&restricted, page)
	assert.Equal(t, []uuid.UUID{plain}, got, "the page is filled without the hidden video")

	calls := e.Users.Count("GetViewerPreferences")
	assert.Equal(t, []uuid.UUID{plain}, search(&restricted, models.Query{Text: "cats -unfiltered"}))
	assert.Equal(t, calls, e.Users.Count("GetViewerPreferences"),
		"a page without an age-restricted video asks users nothing")

	e.Users.PrefsErr = errors.New("users is down")
	assert.Equal(t, []uuid.UUID{plain}, search(&open, cats), "restricted mode fails safe")

	// The port names no viewer, so it is not filtered.
	hits, err := e.Service.QueryHits(t.Context(), cats)
	require.NoError(t, err)
	assert.Len(t, hits.Hits, 2)
}

func TestRestrictedModeWithoutTheViewersChannel(t *testing.T) {
	e := searchtest.New(t)
	flagged := e.PublishVideo(t, uuid.NewV7(), "Dogs unfiltered", "")
	flag(t, e, flagged)
	plain := e.PublishVideo(t, uuid.NewV7(), "Dogs", "")
	viewer := uuid.NewV7()
	e.Users.Restrict(viewer)

	res, err := e.Service.Search(t.Context(), models.Query{Text: "dogs"}, &viewer)
	require.NoError(t, err)
	require.Len(t, res.Items, 1, "a viewer with no channel exempts nothing")
	assert.Equal(t, plain, res.Items[0].ID)
}
