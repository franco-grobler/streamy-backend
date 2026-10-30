package services_test

import (
	"context"
	"sync"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/playlists"
	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
	"github.com/franco-grobler/streamy-backend/internal/playlists/playliststest"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// filled makes a playlist holding n public videos, in order.
func filled(
	t *testing.T,
	e *playliststest.Env,
	owner uuid.UUID,
	n int,
) (*models.Playlist, []*models.Item) {
	t.Helper()

	p := create(t, e, owner, models.VisibilityPublic)
	items := make([]*models.Item, n)
	for i := range n {
		it, err := e.Service.AddItem(t.Context(), p.ID, owner, e.Video.Publish(owner))
		require.NoError(t, err)
		items[i] = it
	}

	p, err := e.Service.FindPlaylist(t.Context(), p.ID, &owner)
	require.NoError(t, err)

	return p, items
}

// order lists the playlist's item ids as the owner sees them.
func order(t *testing.T, e *playliststest.Env, p *models.Playlist) []uuid.UUID {
	t.Helper()

	page, err := e.Service.ListItems(t.Context(), p, &p.OwnerID, nil, 100)
	require.NoError(t, err)

	ids := make([]uuid.UUID, len(page.Items))
	for i, it := range page.Items {
		ids[i] = it.ID
	}

	return ids
}

func ids(items ...*models.Item) []uuid.UUID {
	out := make([]uuid.UUID, len(items))
	for i, it := range items {
		out[i] = it.ID
	}

	return out
}

func TestAddItem(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, items := filled(t, e, owner, 2)

	assert.Equal(t, "1", items[0].Position)
	assert.Equal(t, "2", items[1].Position, "appended at the end")
	assert.False(t, items[0].Unavailable)
	assert.Equal(t, e.Clock.Now(), items[0].AddedAt)
	assert.Equal(t, int64(2), p.ItemCount)

	var conflict *models.ConflictError
	_, err := e.Service.AddItem(t.Context(), p.ID, owner, items[0].VideoID)
	assert.ErrorAs(t, err, &conflict, "a video is in a playlist once")

	_, err = e.Service.AddItem(t.Context(), p.ID, uuid.NewV7(), e.Video.Publish(owner))
	assert.ErrorIs(t, err, models.ErrForbidden)

	_, err = e.Service.AddItem(t.Context(), uuid.NewV7(), owner, e.Video.Publish(owner))
	assert.ErrorIs(t, err, models.ErrNotFound)

	_, err = e.Service.AddItem(t.Context(), p.ID, owner, uuid.NewV7())
	assert.ErrorIs(t, err, models.ErrNoVideo, "an unknown video")

	private := e.Video.Publish(uuid.NewV7())
	e.Video.SetVisibility(private, videocontract.Visibility_VISIBILITY_PRIVATE)
	_, err = e.Service.AddItem(t.Context(), p.ID, owner, private)
	assert.ErrorIs(t, err, models.ErrNoVideo, "someone else's private video")

	mine := e.Video.Publish(owner)
	e.Video.SetVisibility(mine, videocontract.Visibility_VISIBILITY_PRIVATE)
	_, err = e.Service.AddItem(t.Context(), p.ID, owner, mine)
	assert.NoError(t, err, "but one's own private video is fine")

	e.Video.VisibleErr = playliststest.ErrDown
	_, err = e.Service.AddItem(t.Context(), p.ID, owner, e.Video.Publish(owner))
	assert.ErrorIs(t, err, models.ErrUnavailable, "a write needs video's answer")

	liked, err := e.Service.SystemPlaylist(t.Context(), owner, models.KindLiked)
	require.NoError(t, err)
	e.Video.VisibleErr = nil
	_, err = e.Service.AddItem(t.Context(), liked.ID, owner, e.Video.Publish(owner))
	assert.ErrorAs(t, err, &conflict, "Liked Videos is a projection")
}

func TestListItemsPaginates(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, items := filled(t, e, owner, 5)

	first, err := e.Service.ListItems(t.Context(), p, &owner, nil, 2)
	require.NoError(t, err)
	assert.Equal(t, ids(items[:2]...), ids(first.Items...))
	require.NotNil(t, first.Next)
	assert.Equal(t, items[1].ID, first.Next.ID)

	second, err := e.Service.ListItems(t.Context(), p, &owner, first.Next, 2)
	require.NoError(t, err)
	assert.Equal(t, ids(items[2:4]...), ids(second.Items...))

	last, err := e.Service.ListItems(t.Context(), p, &owner, second.Next, 2)
	require.NoError(t, err)
	assert.Equal(t, ids(items[4]), ids(last.Items...))
	assert.Nil(t, last.Next)

	all, err := e.Service.ListItems(t.Context(), p, &owner, nil, 0)
	require.NoError(t, err)
	assert.Len(t, all.Items, 5, "the default limit")
	assert.Nil(t, all.Next)

	empty := create(t, e, owner, models.VisibilityPublic)
	calls := e.Video.Count("IsVisibleTo")
	none, err := e.Service.ListItems(t.Context(), empty, nil, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, none.Items)
	assert.Equal(t, calls, e.Video.Count("IsVisibleTo"), "an empty page asks nobody")
}

// Hydration is one IsVisibleTo call per page, however many items it holds.
func TestListItemsIsOneCallPerPage(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, _ := filled(t, e, owner, 12)

	before := e.Video.Count("IsVisibleTo")
	_, err := e.Service.ListItems(t.Context(), p, nil, nil, 12)
	require.NoError(t, err)
	assert.Equal(t, before+1, e.Video.Count("IsVisibleTo"))
}

// A hidden video is never shown to anyone but the playlist's owner, who sees
// it marked unavailable in its place.
func TestHiddenVideosAreNeverShownToOthers(t *testing.T) {
	e := playliststest.New(t)
	owner, stranger := uuid.NewV7(), uuid.NewV7()
	p, items := filled(t, e, owner, 3)

	// Hidden at the source, before any event has reached the projection.
	e.Video.SetVisibility(items[1].VideoID, videocontract.Visibility_VISIBILITY_PRIVATE)
	// Another's video, so the owner may not watch it either. The owner of
	// items[1]'s video is the playlist owner, who still may.
	other := e.Video.Publish(uuid.NewV7())
	extra, err := e.Service.AddItem(t.Context(), p.ID, owner, other)
	require.NoError(t, err)
	e.Video.SetVisibility(other, videocontract.Visibility_VISIBILITY_PRIVATE)

	for _, viewer := range []*uuid.UUID{nil, &stranger} {
		page, err := e.Service.ListItems(t.Context(), p, viewer, nil, 10)
		require.NoError(t, err)
		assert.Equal(t, ids(items[0], items[2]), ids(page.Items...),
			"hidden items are left out for a viewer other than the owner")
	}

	page, err := e.Service.ListItems(t.Context(), p, &owner, nil, 10)
	require.NoError(t, err)
	require.Equal(t, ids(items[0], items[1], items[2], extra), ids(page.Items...))
	assert.False(t, page.Items[1].Unavailable, "the owner's own private video is watchable")
	assert.True(t, page.Items[3].Unavailable, "someone else's private video is marked in place")
}

// When video cannot answer, the owner is served the projection's marks, and
// anyone else nothing, rather than a guess.
func TestListItemsDegradesSafely(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, items := filled(t, e, owner, 2)
	playliststest.Apply(t, e, videocontract.SubjectDeleted,
		&videocontract.VideoDeleted{VideoId: items[0].VideoID.String()}, e.Service.OnVideoDeleted)
	e.Video.VisibleErr = playliststest.ErrDown

	page, err := e.Service.ListItems(t.Context(), p, &owner, nil, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.True(t, page.Items[0].Unavailable, "the projection knows it was deleted")
	assert.False(t, page.Items[1].Unavailable)

	page, err = e.Service.ListItems(t.Context(), p, nil, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items)
}

func TestMoveItem(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 4)
	ctx := t.Context()

	moved, err := e.Service.MoveItem(ctx, p.ID, owner, it[3].ID, &it[0].ID)
	require.NoError(t, err)
	assert.Equal(t, "1.5", moved.Position, "between its new neighbours")
	assert.Equal(t, ids(it[0], it[3], it[1], it[2]), order(t, e, p))

	moved, err = e.Service.MoveItem(ctx, p.ID, owner, it[2].ID, nil)
	require.NoError(t, err)
	assert.Equal(t, "0", moved.Position, "to the front")
	assert.Equal(t, ids(it[2], it[0], it[3], it[1]), order(t, e, p))

	moved, err = e.Service.MoveItem(ctx, p.ID, owner, it[2].ID, &it[1].ID)
	require.NoError(t, err)
	assert.Equal(t, "3", moved.Position, "after the last")
	assert.Equal(t, ids(it[0], it[3], it[1], it[2]), order(t, e, p))

	moved, err = e.Service.MoveItem(ctx, p.ID, owner, it[0].ID, &it[0].ID)
	require.NoError(t, err)
	assert.Equal(t, "1", moved.Position, "after itself is where it already is")

	moved, err = e.Service.MoveItem(ctx, p.ID, owner, it[0].ID, &it[3].ID)
	require.NoError(t, err, "a move to where it already is")
	assert.Equal(t, ids(it[3], it[0], it[1], it[2]), order(t, e, p))
	_ = moved

	_, err = e.Service.MoveItem(ctx, p.ID, uuid.NewV7(), it[0].ID, nil)
	assert.ErrorIs(t, err, models.ErrForbidden)
	_, err = e.Service.MoveItem(ctx, p.ID, owner, uuid.NewV7(), nil)
	assert.ErrorIs(t, err, models.ErrNotFound)
	missing := uuid.NewV7()
	_, err = e.Service.MoveItem(ctx, p.ID, owner, it[0].ID, &missing)
	assert.ErrorIs(t, err, models.ErrNotFound)
}

func TestMoveOnlyItem(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 1)

	moved, err := e.Service.MoveItem(t.Context(), p.ID, owner, it[0].ID, nil)
	require.NoError(t, err)
	assert.Equal(t, "0", moved.Position)
}

// A move is one row update: nothing else in the list is rewritten, however
// long it is.
func TestMoveRewritesOneRow(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 50)

	before := positions(t, e, p)
	_, err := e.Service.MoveItem(t.Context(), p.ID, owner, it[49].ID, &it[0].ID)
	require.NoError(t, err)
	after := positions(t, e, p)

	changed := 0
	for id, pos := range before {
		if after[id] != pos {
			changed++
		}
	}
	assert.Equal(t, 1, changed)
}

func positions(t *testing.T, e *playliststest.Env, p *models.Playlist) map[uuid.UUID]string {
	t.Helper()

	page, err := e.Service.ListItems(t.Context(), p, &p.OwnerID, nil, 100)
	require.NoError(t, err)

	out := map[uuid.UUID]string{}
	for _, it := range page.Items {
		out[it.ID] = it.Position
	}

	return out
}

// Repeatedly moving into the same gap halves it each time; once a position
// would need more digits than configured, the playlist is renumbered first
// and the order survives.
func TestRebalance(t *testing.T) {
	e := playliststest.NewWithConfig(t, playlists.Config{Ordering: playlists.Ordering{MaxScale: 3}})
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 3)
	ctx := t.Context()

	// Alternate the last two items into the gap after the first.
	for i := range 8 {
		mover := it[1+(i%2)]
		_, err := e.Service.MoveItem(ctx, p.ID, owner, mover.ID, &it[0].ID)
		require.NoError(t, err)
		other := it[1+((i+1)%2)]
		want := []*models.Item{it[0], mover, other}
		assert.Equal(t, ids(want...), order(t, e, p), "after move %d", i)
	}

	for id, pos := range positions(t, e, p) {
		assert.LessOrEqual(t, len(pos), 6, "position %s of %s stayed short", pos, id)
	}
}

// Concurrent moves are serialised by the playlist's row lock, so the list
// ends in a consistent order with every item present exactly once.
func TestConcurrentMovesAreSafe(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 6)

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		wg.Go(func() {
			mover := it[1+i%5]
			_, err := e.Service.MoveItem(context.Background(), p.ID, owner, mover.ID, &it[0].ID)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	got := order(t, e, p)
	require.Len(t, got, 6)
	assert.Equal(t, it[0].ID, got[0], "the anchor stays first")

	seen := map[string]bool{}
	for _, pos := range positions(t, e, p) {
		assert.False(t, seen[pos], "two items share position %s", pos)
		seen[pos] = true
	}
}

func TestRemoveItem(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	p, it := filled(t, e, owner, 2)
	ctx := t.Context()

	assert.ErrorIs(t, e.Service.RemoveItem(ctx, p.ID, uuid.NewV7(), it[0].ID), models.ErrForbidden)
	require.NoError(t, e.Service.RemoveItem(ctx, p.ID, owner, it[0].ID))
	assert.ErrorIs(t, e.Service.RemoveItem(ctx, p.ID, owner, it[0].ID), models.ErrNotFound)
	assert.Equal(t, ids(it[1]), order(t, e, p))

	got, err := e.Service.FindPlaylist(ctx, p.ID, &owner)
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.ItemCount)

	liked, err := e.Service.SystemPlaylist(ctx, owner, models.KindLiked)
	require.NoError(t, err)
	var conflict *models.ConflictError
	assert.ErrorAs(t, e.Service.RemoveItem(ctx, liked.ID, owner, uuid.NewV7()), &conflict)
}

func TestWatchLater(t *testing.T) {
	e := playliststest.New(t)
	owner := uuid.NewV7()
	ctx := t.Context()
	a, b := e.Video.Publish(uuid.NewV7()), e.Video.Publish(uuid.NewV7())

	first, err := e.Service.SaveForLater(ctx, owner, a)
	require.NoError(t, err)
	again, err := e.Service.SaveForLater(ctx, owner, a)
	require.NoError(t, err)
	assert.Equal(t, first.ID, again.ID, "idempotent")
	second, err := e.Service.SaveForLater(ctx, owner, b)
	require.NoError(t, err)

	p, err := e.Service.SystemPlaylist(ctx, owner, models.KindWatchLater)
	require.NoError(t, err)
	assert.Equal(t, int64(2), p.ItemCount)
	assert.Equal(t, ids(first, second), order(t, e, p), "saved to the end")
	assert.Equal(t, "https://img.test/"+a.String()+".jpg", p.ThumbnailURL)

	// Watch Later is an ordinary row: it can be reordered through the
	// generic path too.
	_, err = e.Service.MoveItem(ctx, p.ID, owner, second.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, ids(second, first), order(t, e, p))

	_, err = e.Service.SaveForLater(ctx, owner, uuid.NewV7())
	assert.ErrorIs(t, err, models.ErrNoVideo)

	require.NoError(t, e.Service.RemoveFromWatchLater(ctx, owner, a))
	require.NoError(t, e.Service.RemoveFromWatchLater(ctx, owner, a), "removing it twice is fine")
	assert.Equal(t, ids(second), order(t, e, p))

	e.Video.VisibleErr = playliststest.ErrDown
	_, err = e.Service.SaveForLater(ctx, owner, a)
	assert.ErrorIs(t, err, models.ErrUnavailable)
}
