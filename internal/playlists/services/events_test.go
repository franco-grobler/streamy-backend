package services_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/internal/playlists/playliststest"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
)

func at(e *playliststest.Env, offset time.Duration) *timestamppb.Timestamp {
	return timestamppb.New(e.Clock.Now().Add(offset))
}

func visibility(
	t *testing.T,
	e *playliststest.Env,
	video uuid.UUID,
	vis videocontract.Visibility,
	offset time.Duration,
) {
	t.Helper()
	playliststest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: vis, OccurredAt: at(e, offset),
		}, e.Service.OnVideoVisibilityChanged)
}

// unavailable reports the projection's mark for each item, as the owner
// sees them with video unable to answer.
func marks(t *testing.T, e *playliststest.Env, p *models.Playlist) []bool {
	t.Helper()

	prev := e.Video.VisibleErr
	e.Video.VisibleErr = playliststest.ErrDown
	defer func() { e.Video.VisibleErr = prev }()

	page, err := e.Service.ListItems(t.Context(), p, &p.OwnerID, nil, 100)
	require.NoError(t, err)

	out := make([]bool, len(page.Items))
	for i, it := range page.Items {
		out[i] = it.Unavailable
	}

	return out
}

func TestVisibilityMarksAndRestoresInPlace(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 3)
	video := it[1].VideoID

	visibility(t, e, video, videocontract.Visibility_VISIBILITY_PRIVATE, time.Second)
	assert.Equal(t, []bool{false, true, false}, marks(t, e, p))

	visibility(t, e, video, videocontract.Visibility_VISIBILITY_UNLISTED, 2*time.Second)
	assert.Equal(t, []bool{false, false, false}, marks(t, e, p), "restored in its position")
	assert.Equal(t, ids(it...), order(t, e, p))
}

// Delivery is unordered: a private-then-public pair settles on whichever
// happened last, whatever order it arrives in.
func TestVisibilityIgnoresStaleEvents(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 1)
	video := it[0].VideoID

	visibility(t, e, video, videocontract.Visibility_VISIBILITY_PUBLIC, 2*time.Second)
	visibility(t, e, video, videocontract.Visibility_VISIBILITY_PRIVATE, time.Second)
	assert.Equal(t, []bool{false}, marks(t, e, p), "the older private event is discarded")

	visibility(t, e, video, videocontract.Visibility_VISIBILITY_PRIVATE, 3*time.Second)
	assert.Equal(t, []bool{true}, marks(t, e, p))

	visibility(t, e, video, videocontract.Visibility_VISIBILITY_UNSPECIFIED, 4*time.Second)
	assert.Equal(t, []bool{true}, marks(t, e, p), "an event without a visibility is ignored")
}

// A deleted video stays marked in place: no later or earlier visibility event
// restores it.
func TestDeletionIsTerminal(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 2)
	video := it[0].VideoID

	visibility(t, e, video, videocontract.Visibility_VISIBILITY_PUBLIC, 5*time.Second)
	playliststest.Apply(t, e, videocontract.SubjectDeleted, &videocontract.VideoDeleted{
		VideoId: video.String(), OccurredAt: at(e, time.Second),
	}, e.Service.OnVideoDeleted)
	assert.Equal(t, []bool{true, false}, marks(t, e, p),
		"deletion applies even when older than the last visibility change")

	visibility(t, e, video, videocontract.Visibility_VISIBILITY_PUBLIC, 10*time.Second)
	assert.Equal(t, []bool{true, false}, marks(t, e, p))
	assert.Equal(t, 2, len(order(t, e, p)), "retained, not removed")
}

func TestMalformedVideoEventsAreDropped(t *testing.T) {
	e := playliststest.New(t)
	playliststest.Apply(t, e, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: "junk"}, e.Service.OnVideoDeleted)
	assert.Zero(t, e.Count(t, `select count(*) from playlist.video_states`))
}

func rate(
	t *testing.T,
	e *playliststest.Env,
	viewer, video uuid.UUID,
	rating engagementcontract.Rating,
	offset time.Duration,
) {
	t.Helper()
	playliststest.Apply(t, e, engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{
			ViewerId: viewer.String(), VideoId: video.String(), Current: rating,
			OccurredAt: at(e, offset),
		}, e.Service.OnRatingChanged)
}

func likedVideos(t *testing.T, e *playliststest.Env, viewer uuid.UUID) []uuid.UUID {
	t.Helper()

	p, err := e.Service.SystemPlaylist(t.Context(), viewer, models.KindLiked)
	require.NoError(t, err)
	page, err := e.Service.ListItems(t.Context(), p, &viewer, nil, 100)
	require.NoError(t, err)

	out := make([]uuid.UUID, len(page.Items))
	for i, it := range page.Items {
		out[i] = it.VideoID
	}

	return out
}

func TestLikedVideosProjection(t *testing.T) {
	e := playliststest.New(t)
	viewer := uuid.NewV7()
	a, b := e.Video.Publish(uuid.NewV7()), e.Video.Publish(uuid.NewV7())

	rate(t, e, viewer, a, engagementcontract.Rating_RATING_LIKE, time.Second)
	rate(t, e, viewer, b, engagementcontract.Rating_RATING_LIKE, 2*time.Second)
	assert.Equal(t, []uuid.UUID{b, a}, likedVideos(t, e, viewer), "newest like first")

	rate(t, e, viewer, a, engagementcontract.Rating_RATING_DISLIKE, 3*time.Second)
	assert.Equal(t, []uuid.UUID{b}, likedVideos(t, e, viewer))

	rate(t, e, viewer, b, engagementcontract.Rating_RATING_NONE, 4*time.Second)
	assert.Empty(t, likedVideos(t, e, viewer))

	p, err := e.Service.SystemPlaylist(t.Context(), viewer, models.KindLiked)
	require.NoError(t, err)
	assert.Zero(t, p.ItemCount)
}

// A like and an unlike may arrive in either order; Liked Videos keeps the
// later one.
func TestLikedVideosIgnoresStaleRatings(t *testing.T) {
	e := playliststest.New(t)
	viewer := uuid.NewV7()
	video := e.Video.Publish(uuid.NewV7())

	rate(t, e, viewer, video, engagementcontract.Rating_RATING_NONE, 2*time.Second)
	rate(t, e, viewer, video, engagementcontract.Rating_RATING_LIKE, time.Second)
	assert.Empty(t, likedVideos(t, e, viewer), "the older like is discarded")

	rate(t, e, viewer, video, engagementcontract.Rating_RATING_LIKE, 3*time.Second)
	rate(t, e, viewer, video, engagementcontract.Rating_RATING_LIKE, 4*time.Second)
	assert.Equal(t, []uuid.UUID{video}, likedVideos(t, e, viewer), "a repeated like is one item")

	playliststest.Apply(t, e, engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{ViewerId: "junk", VideoId: video.String()},
		e.Service.OnRatingChanged)
}

// A redelivered event is dropped by outbox.On, so applying it twice is
// applying it once.
func TestConsumersAreIdempotent(t *testing.T) {
	e := playliststest.New(t)
	viewer := uuid.NewV7()
	video := e.Video.Publish(uuid.NewV7())

	h := outbox.On(
		e.Service.Outbox(),
		e.DB.DB,
		"playlists.rating-changed",
		e.Service.OnRatingChanged,
	)
	msg := e.Message(t, engagementcontract.SubjectRatingChanged,
		&engagementcontract.EngagementRatingChanged{
			ViewerId: viewer.String(), VideoId: video.String(),
			Current: engagementcontract.Rating_RATING_LIKE, OccurredAt: at(e, 0),
		})
	require.NoError(t, h(context.Background(), msg))

	// The video is unliked, then the original like is redelivered.
	rate(t, e, viewer, video, engagementcontract.Rating_RATING_NONE, time.Second)
	require.NoError(t, h(context.Background(), msg))
	assert.Empty(t, likedVideos(t, e, viewer))
	assert.Equal(t, 1, e.Count(t, `select count(*) from playlist.processed_events`))
}

func TestProfileDeleted(t *testing.T) {
	e := playliststest.New(t)
	user, other := uuid.NewV7(), uuid.NewV7()
	mine := create(t, e, user, models.VisibilityPublic)
	_, err := e.Service.AddItem(t.Context(), mine.ID, user, e.Video.Publish(user))
	require.NoError(t, err)
	rate(t, e, user, e.Video.Publish(other), engagementcontract.Rating_RATING_LIKE, 0)
	theirs := create(t, e, other, models.VisibilityPublic)

	playliststest.Apply(t, e, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: user.String()}, e.Service.OnProfileDeleted)

	assert.Equal(t, 1, e.Count(t, `select count(*) from playlist.playlists`))
	_, err = e.Service.FindPlaylist(t.Context(), theirs.ID, &other)
	assert.NoError(t, err)
	assert.Zero(t, e.Count(t, `select count(*) from playlist.items`))
	assert.Zero(t, e.Count(t, `select count(*) from playlist.ratings`))

	evs := changes(t, e)
	last := evs[len(evs)-1]
	assert.Equal(t, playlistscontract.Change_CHANGE_DELETED, last.GetChange())
	assert.Equal(t, mine.ID.String(), last.GetPlaylistId(), "only the user playlist is announced")

	playliststest.Apply(t, e, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: "junk"}, e.Service.OnProfileDeleted)
	playliststest.Apply(t, e, userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{UserId: user.String()}, e.Service.OnProfileDeleted)
}

// The payload's own timestamp orders events; the envelope's stands in when
// the payload has none.
func TestOccurredAtFallsBackToTheEnvelope(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 1)
	video := it[0].VideoID

	// Stamped by the envelope at the clock's now.
	playliststest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: video.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
		}, e.Service.OnVideoVisibilityChanged)
	visibility(t, e, video, videocontract.Visibility_VISIBILITY_PUBLIC, -time.Second)
	assert.Equal(t, []bool{true}, marks(t, e, p))
}

func TestEventDatabaseFailures(t *testing.T) {
	e := playliststest.New(t)
	tx, err := e.DB.Begin()
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	msg := e.Message(t, "x", &videocontract.VideoDeleted{})

	video := uuid.NewV7().String()
	assert.Error(t, e.Service.OnVideoDeleted(t.Context(), tx, msg,
		&videocontract.VideoDeleted{VideoId: video}))
	assert.Error(t, e.Service.OnRatingChanged(t.Context(), tx, msg,
		&engagementcontract.EngagementRatingChanged{ViewerId: video, VideoId: video}))
	assert.Error(t, e.Service.OnProfileDeleted(t.Context(), tx, msg,
		&userscontract.UsersProfileDeleted{UserId: video}))
}
