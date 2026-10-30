package services_test

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/comments/commentstest"
	"github.com/franco-grobler/streamy-backend/internal/comments/models"
	"github.com/franco-grobler/streamy-backend/internal/comments/services"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

type fixture struct {
	t     *testing.T
	s     *services.Store
	db    *pgtest.DB
	video uuid.UUID
	// channel owns the video.
	channel uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	db := commentstest.NewDB(t)
	ob, err := outbox.New("comments")
	require.NoError(t, err)

	return &fixture{
		t: t, db: db, s: services.NewStore(db.DB, ob, []string{"https://", " WWW. ", ""}),
		video: uuid.NewV7(), channel: uuid.NewV7(),
	}
}

// write comments as a new author, as a top-level comment or a reply.
func (f *fixture) write(text string, parent *uuid.UUID) *models.Comment {
	f.t.Helper()
	c, err := f.s.Create(f.t.Context(), f.newComment(text, parent))
	require.NoError(f.t, err)
	return c
}

func (f *fixture) newComment(text string, parent *uuid.UUID) models.NewComment {
	return models.NewComment{
		VideoID: f.video, VideoChannelID: f.channel,
		AuthorChannelID: uuid.NewV7(), AuthorUserID: uuid.NewV7(),
		ParentID: parent, Text: text,
	}
}

func (f *fixture) events() []commentstest.Event { return commentstest.Events(f.t, f.db) }

func (f *fixture) count() int64 {
	f.t.Helper()
	n, err := f.s.Counts(f.t.Context(), []uuid.UUID{f.video})
	require.NoError(f.t, err)
	return n[f.video]
}

func (f *fixture) get(id uuid.UUID) *models.Comment {
	f.t.Helper()
	c, err := f.s.Get(f.t.Context(), id, nil)
	require.NoError(f.t, err)
	return c
}

func (f *fixture) settings(s models.Settings) {
	f.t.Helper()
	s.ChannelID = f.channel
	_, err := f.s.ReplaceSettings(f.t.Context(), s)
	require.NoError(f.t, err)
}

func (f *fixture) inTx(fn func(tx *sql.Tx) error) {
	f.t.Helper()
	require.NoError(f.t, pg.InTx(f.t.Context(), f.db.DB, fn))
}

func TestCreatePublishesAndCounts(t *testing.T) {
	f := newFixture(t)

	top := f.write("first!", nil)
	assert.Equal(t, models.StatePublished, top.State)
	assert.Equal(t, "first!", top.Text)
	assert.Nil(t, top.ParentID)
	assert.Equal(t, int64(1), f.count())

	reply := f.write("a reply", &top.ID)
	assert.Equal(t, top.ID, *reply.ParentID)
	assert.Equal(t, int64(1), f.get(top.ID).ReplyCount)
	assert.Equal(t, int64(2), f.count(), "replies count too")

	created := commentstest.Only[commentscontract.CommentsCommentCreated](
		t, f.events(), commentscontract.SubjectCommentCreated)
	require.Len(t, created, 2)
	assert.Equal(t, f.channel.String(), created[0].GetVideoChannelId())
	assert.Empty(t, created[0].GetParentId())
	assert.Equal(t, top.ID.String(), created[1].GetParentId())
	assert.Equal(t, top.AuthorChannelID.String(), created[1].GetParentAuthorChannelId(),
		"so notifications can tell the parent's author")
}

func TestCreateRefusesWhatCannotBeReplied(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	top := f.write("top", nil)
	reply := f.write("reply", &top.ID)

	_, err := f.s.Create(ctx, f.newComment("third level", &reply.ID))
	require.ErrorIs(t, err, models.ErrNotTopLevel, "the tree is two levels")

	missing := uuid.NewV7()
	_, err = f.s.Create(ctx, f.newComment("to nothing", &missing))
	require.ErrorIs(t, err, models.ErrNotFound)

	require.NoError(t, f.s.Delete(ctx, top.ID))
	_, err = f.s.Create(ctx, f.newComment("to a deleted parent", &top.ID))
	require.ErrorIs(t, err, models.ErrNotFound)

	f.inTx(func(tx *sql.Tx) error { return f.s.DeleteVideo(ctx, tx, f.video) })
	_, err = f.s.Create(ctx, f.newComment("on a deleted video", nil))
	require.ErrorIs(t, err, models.ErrNotFound)
}

func TestModerationHoldsOnArrival(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	blocked := uuid.NewV7()
	f.settings(models.Settings{
		Policy: models.PolicyOpen, HoldSuspected: true,
		BlockedWords: []string{" Spoiler ", "spoiler", ""}, BlockedChannelIDs: []uuid.UUID{blocked},
	})

	cases := map[string]struct {
		text   string
		author uuid.UUID
		want   models.Reason
	}{
		"blocked word, ignoring case": {
			"huge SPOILERS ahead",
			uuid.NewV7(),
			models.ReasonBlockedWord,
		},
		"blocked author": {"hello", blocked, models.ReasonBlockedAuthor},
		"suspected link": {
			"visit https://spam.test",
			uuid.NewV7(),
			models.ReasonPolicy,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			nc := f.newComment(tc.text, nil)
			nc.AuthorChannelID = tc.author
			c, err := f.s.Create(ctx, nc)
			require.NoError(t, err)
			assert.Equal(t, models.StateHeld, c.State)

			page, err := f.s.Queue(ctx, f.channel, &tc.want, "", 10)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			assert.Equal(t, c.ID, page.Items[0].Comment.ID)
		})
	}

	ok := f.write("a fine comment", nil)
	assert.Equal(t, models.StatePublished, ok.State)
	assert.Equal(t, int64(1), f.count(), "held comments are not counted")

	events := f.events()
	assert.Len(t, commentstest.Only[commentscontract.CommentsCommentCreated](
		t, events, commentscontract.SubjectCommentCreated), 1, "a held comment has not happened")
	flagged := commentstest.Only[commentscontract.CommentsCommentFlagged](
		t, events, commentscontract.SubjectCommentFlagged)
	require.Len(t, flagged, 3)
	causes := map[commentscontract.FlagCause]bool{}
	for _, e := range flagged {
		causes[e.GetCause()] = true
	}
	assert.Equal(t, map[commentscontract.FlagCause]bool{
		commentscontract.FlagCause_FLAG_CAUSE_BLOCKED_WORD:   true,
		commentscontract.FlagCause_FLAG_CAUSE_BLOCKED_AUTHOR: true,
		commentscontract.FlagCause_FLAG_CAUSE_POLICY:         true,
	}, causes)

	f.settings(models.Settings{Policy: models.PolicyHoldAll})
	held := f.write("anything", nil)
	assert.Equal(t, models.StateHeld, held.State)

	f.settings(models.Settings{Policy: models.PolicyDisabled})
	_, err := f.s.Create(ctx, f.newComment("anything", nil))
	require.ErrorIs(t, err, models.ErrCommentsDisabled)

	depth, err := f.s.QueueDepth(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(4), depth)
}

func TestSettingsAreReplacedWhole(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	defaults, err := f.s.GetSettings(ctx, f.channel)
	require.NoError(t, err)
	assert.Equal(t, models.Settings{
		ChannelID: f.channel, Policy: models.PolicyOpen,
		BlockedWords: []string{}, BlockedChannelIDs: []uuid.UUID{},
	}, *defaults)

	a, b := uuid.NewV7(), uuid.NewV7()
	got, err := f.s.ReplaceSettings(ctx, models.Settings{
		ChannelID: f.channel, Policy: models.PolicyHoldAll, HoldSuspected: true,
		BlockedWords: []string{"Zebra", "apple", "APPLE"}, BlockedChannelIDs: []uuid.UUID{b, a, a},
	})
	require.NoError(t, err)
	assert.Equal(t, models.PolicyHoldAll, got.Policy)
	assert.True(t, got.HoldSuspected)
	assert.Equal(t, []string{"apple", "zebra"}, got.BlockedWords)
	assert.ElementsMatch(t, []uuid.UUID{a, b}, got.BlockedChannelIDs)

	got, err = f.s.ReplaceSettings(
		ctx,
		models.Settings{ChannelID: f.channel, Policy: models.PolicyOpen},
	)
	require.NoError(t, err)
	assert.Empty(t, got.BlockedWords)
	assert.Empty(t, got.BlockedChannelIDs)
	assert.False(t, got.HoldSuspected)
}

func TestThreadOrdersAndPaginates(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	var top []*models.Comment
	for range 5 {
		top = append(top, f.write("comment", nil))
	}
	// Relevance: top[1] scores three likes, top[3] two replies at two each;
	// top[0] is pinned.
	for range 3 {
		_, err := f.s.SetRating(ctx, top[1].ID, uuid.NewV7(), models.RatingLike)
		require.NoError(t, err)
	}
	f.write("reply", &top[3].ID)
	f.write("reply", &top[3].ID)
	_, err := f.s.SetPinned(ctx, top[0].ID, true)
	require.NoError(t, err)

	// A deleted comment with replies stays as a placeholder; one without
	// leaves the thread.
	withReplies := f.write("doomed", nil)
	f.write("orphan-to-be", &withReplies.ID)
	require.NoError(t, f.s.Delete(ctx, withReplies.ID))
	require.NoError(t, f.s.Delete(ctx, top[4].ID))

	walk := func(sort models.Sort, limit int) []uuid.UUID {
		var ids []uuid.UUID
		cursor := ""
		for {
			page, err := f.s.ListThread(ctx, models.ThreadQuery{
				VideoID: f.video, Sort: sort, Cursor: cursor, Limit: limit,
			})
			require.NoError(t, err)
			for _, c := range page.Items {
				ids = append(ids, c.ID)
				if c.ID == withReplies.ID {
					assert.Equal(t, models.StateDeleted, c.State)
					assert.Empty(t, c.Text, "a deleted comment's text is gone")
				}
			}
			if page.Next == "" {
				return ids
			}
			cursor = page.Next
		}
	}

	relevance := walk(models.SortRelevance, 2)
	require.Len(t, relevance, 5)
	assert.Equal(t, top[0].ID, relevance[0], "pinned first")
	assert.Equal(t, top[3].ID, relevance[1], "a reply weighs two")
	assert.Equal(t, top[1].ID, relevance[2])
	assert.Equal(t, []uuid.UUID{withReplies.ID, top[2].ID}, relevance[3:],
		"the placeholder still scores its reply")

	recency := walk(models.SortRecency, 2)
	assert.Equal(
		t,
		[]uuid.UUID{top[0].ID, withReplies.ID, top[3].ID, top[2].ID, top[1].ID},
		recency,
	)

	page, err := f.s.ListThread(
		ctx,
		models.ThreadQuery{VideoID: f.video, Sort: models.SortRecency, Limit: 1},
	)
	require.NoError(t, err)
	_, err = f.s.ListThread(ctx, models.ThreadQuery{
		VideoID: f.video, Sort: models.SortRelevance, Cursor: page.Next, Limit: 1,
	})
	require.ErrorIs(t, err, models.ErrInvalidCursor, "a cursor belongs to its order")
	for _, bad := range []string{"!!", "YQ", "cmVjZW5jeXwyfDF8eA", "cmVjZW5jeXwxfHh8eA", "cmVjZW5jeXwxfDF8eA"} {
		_, err = f.s.ListThread(
			ctx,
			models.ThreadQuery{VideoID: f.video, Sort: models.SortRecency, Cursor: bad, Limit: 1},
		)
		require.ErrorIs(t, err, models.ErrInvalidCursor, bad)
	}
}

func TestRepliesAreOldestFirstAndCarryTheViewersRating(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	top := f.write("top", nil)
	viewer := uuid.NewV7()

	var replies []uuid.UUID
	for range 3 {
		replies = append(replies, f.write("reply", &top.ID).ID)
	}
	_, err := f.s.SetRating(ctx, replies[1], viewer, models.RatingDislike)
	require.NoError(t, err)

	first, err := f.s.ListReplies(ctx, top.ID, "", 2, &viewer)
	require.NoError(t, err)
	require.Len(t, first.Items, 2)
	assert.Equal(t, replies[0], first.Items[0].ID)
	assert.Equal(t, models.RatingDislike, first.Items[1].ViewerRating)

	rest, err := f.s.ListReplies(ctx, top.ID, first.Next, 2, nil)
	require.NoError(t, err)
	require.Len(t, rest.Items, 1)
	assert.Equal(t, replies[2], rest.Items[0].ID)
	assert.Empty(t, rest.Next)

	_, err = f.s.ListReplies(ctx, top.ID, "nope", 2, nil)
	require.ErrorIs(t, err, models.ErrInvalidCursor)
}

func TestEditAndDelete(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	top := f.write("top", nil)
	reply := f.write("reply", &top.ID)

	edited, err := f.s.Edit(ctx, reply.ID, "edited reply")
	require.NoError(t, err)
	assert.True(t, edited.Edited)
	assert.Equal(t, "edited reply", edited.Text)

	require.NoError(t, f.s.Delete(ctx, reply.ID))
	assert.Equal(t, int64(0), f.get(top.ID).ReplyCount)
	assert.Equal(t, int64(1), f.count())
	assert.Equal(t, models.StateDeleted, f.get(reply.ID).State)

	require.ErrorIs(t, f.s.Delete(ctx, reply.ID), models.ErrNotFound)
	_, err = f.s.Edit(ctx, reply.ID, "too late")
	require.ErrorIs(t, err, models.ErrNotFound)
	require.ErrorIs(t, f.s.Delete(ctx, uuid.NewV7()), models.ErrNotFound)
	_, err = f.s.Get(ctx, uuid.NewV7(), nil)
	require.ErrorIs(t, err, models.ErrNotFound)

	deleted := commentstest.Only[commentscontract.CommentsCommentDeleted](
		t, f.events(), commentscontract.SubjectCommentDeleted)
	require.Len(t, deleted, 1)
	assert.Equal(t, reply.ID.String(), deleted[0].GetCommentId())

	// A held comment leaves the queue when deleted, and was never announced.
	f.settings(models.Settings{Policy: models.PolicyHoldAll})
	held := f.write("held", nil)
	require.NoError(t, f.s.Delete(ctx, held.ID))
	depth, err := f.s.QueueDepth(ctx)
	require.NoError(t, err)
	assert.Zero(t, depth)
	assert.Len(t, commentstest.Only[commentscontract.CommentsCommentDeleted](
		t, f.events(), commentscontract.SubjectCommentDeleted), 1)
}

func TestCommentRatings(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	c := f.write("rate me", nil)
	viewer := uuid.NewV7()

	got, err := f.s.SetRating(ctx, c.ID, viewer, models.RatingLike)
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.Likes)
	assert.Equal(t, models.RatingLike, got.ViewerRating)

	got, err = f.s.SetRating(ctx, c.ID, viewer, models.RatingLike)
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.Likes, "a double tap does not toggle")

	got, err = f.s.SetRating(ctx, c.ID, viewer, models.RatingDislike)
	require.NoError(t, err)
	assert.Equal(t, int64(0), got.Likes)
	assert.Equal(t, int64(1), got.Dislikes)

	got, err = f.s.SetRating(ctx, c.ID, viewer, models.RatingNone)
	require.NoError(t, err)
	assert.Equal(t, int64(0), got.Dislikes)
	assert.Equal(t, models.RatingNone, got.ViewerRating)

	require.NoError(t, f.s.Delete(ctx, c.ID))
	_, err = f.s.SetRating(ctx, c.ID, viewer, models.RatingLike)
	require.ErrorIs(t, err, models.ErrNotFound)
}

func TestCommentRatingCountersAreCorrectUnderConcurrency(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	c := f.write("popular", nil)
	flipper := uuid.NewV7()

	var wg sync.WaitGroup
	for i := range 20 {
		user := uuid.NewV7()
		wg.Go(func() {
			for range 2 {
				_, _ = f.s.SetRating(ctx, c.ID, user, models.RatingLike)
			}
		})
		wg.Go(func() {
			r := []models.Rating{models.RatingLike, models.RatingDislike, models.RatingNone}[i%3]
			_, _ = f.s.SetRating(ctx, c.ID, flipper, r)
		})
	}
	wg.Wait()

	var likes, dislikes int64
	require.NoError(t, f.db.QueryRowContext(ctx, `
		select count(*) filter (where rating = 'like'), count(*) filter (where rating = 'dislike')
		from comments.comment_ratings where comment_id = $1`, c.ID.String()).Scan(&likes, &dislikes))
	got := f.get(c.ID)
	assert.Equal(t, likes, got.Likes)
	assert.Equal(t, dislikes, got.Dislikes)
	assert.GreaterOrEqual(t, likes, int64(20))
}

func TestConcurrentRepliesCountExactly(t *testing.T) {
	f := newFixture(t)
	top := f.write("top", nil)

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			if _, err := f.s.Create(t.Context(), f.newComment("reply", &top.ID)); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	assert.Equal(t, int64(20), f.get(top.ID).ReplyCount)
	assert.Equal(t, int64(21), f.count())
}

func TestPinsAndHearts(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	a, b := f.write("a", nil), f.write("b", nil)
	reply := f.write("reply", &a.ID)

	got, err := f.s.SetPinned(ctx, a.ID, true)
	require.NoError(t, err)
	assert.True(t, got.Pinned)
	_, err = f.s.SetPinned(ctx, b.ID, true)
	require.NoError(t, err)
	assert.False(t, f.get(a.ID).Pinned, "one pinned comment per video")
	got, err = f.s.SetPinned(ctx, b.ID, false)
	require.NoError(t, err)
	assert.False(t, got.Pinned)

	_, err = f.s.SetPinned(ctx, reply.ID, true)
	require.ErrorIs(t, err, models.ErrNotTopLevel)
	_, err = f.s.SetPinned(ctx, uuid.NewV7(), true)
	require.ErrorIs(t, err, models.ErrNotFound)

	got, err = f.s.SetHearted(ctx, reply.ID, true)
	require.NoError(t, err)
	assert.True(t, got.Hearted)
	got, err = f.s.SetHearted(ctx, reply.ID, false)
	require.NoError(t, err)
	assert.False(t, got.Hearted)

	require.NoError(t, f.s.Delete(ctx, b.ID))
	_, err = f.s.SetPinned(ctx, b.ID, true)
	require.ErrorIs(t, err, models.ErrNotFound)
	_, err = f.s.SetHearted(ctx, b.ID, true)
	require.ErrorIs(t, err, models.ErrNotFound)
}

func TestReportsQueueOnce(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	c := f.write("controversial", nil)
	detail := "it is spam"

	for _, r := range []models.Report{
		{CommentID: c.ID, ReporterID: uuid.NewV7(), Reason: "spam", Detail: &detail},
		{CommentID: c.ID, ReporterID: uuid.NewV7(), Reason: "harassment"},
	} {
		require.NoError(t, f.s.Report(ctx, r))
		// The same reporter again counts once.
		require.NoError(t, f.s.Report(ctx, r))
	}

	reported := models.ReasonReported
	page, err := f.s.Queue(ctx, f.channel, &reported, "", 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	item := page.Items[0]
	assert.Equal(t, models.ReasonReported, item.Reason)
	assert.Equal(t, int32(2), item.ReportCount)
	assert.Equal(t, []string{"harassment", "spam"}, item.ReportReasons)
	assert.Equal(
		t,
		models.StatePublished,
		item.Comment.State,
		"a reported comment stays up until decided",
	)

	flagged := commentstest.Only[commentscontract.CommentsCommentFlagged](
		t, f.events(), commentscontract.SubjectCommentFlagged)
	require.Len(t, flagged, 1)
	assert.Equal(t, commentscontract.FlagCause_FLAG_CAUSE_REPORTED, flagged[0].GetCause())

	require.ErrorIs(t, f.s.Report(ctx, models.Report{
		CommentID: uuid.NewV7(), ReporterID: uuid.NewV7(), Reason: "spam",
	}), models.ErrNotFound)
}

func TestQueuePaginatesOldestFirst(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.settings(models.Settings{Policy: models.PolicyHoldAll})

	var held []uuid.UUID
	for range 3 {
		held = append(held, f.write("held", nil).ID)
	}

	first, err := f.s.Queue(ctx, f.channel, nil, "", 2)
	require.NoError(t, err)
	require.Len(t, first.Items, 2)
	assert.Equal(t, held[0], first.Items[0].Comment.ID)
	assert.Zero(t, first.Items[0].ReportCount)
	assert.Empty(t, first.Items[0].ReportReasons)

	rest, err := f.s.Queue(ctx, f.channel, nil, first.Next, 2)
	require.NoError(t, err)
	require.Len(t, rest.Items, 1)
	assert.Equal(t, held[2], rest.Items[0].Comment.ID)
	assert.Empty(t, rest.Next)

	other, err := f.s.Queue(ctx, uuid.NewV7(), nil, "", 2)
	require.NoError(t, err)
	assert.Empty(t, other.Items)

	_, err = f.s.Queue(ctx, f.channel, nil, "zz", 2)
	require.ErrorIs(t, err, models.ErrInvalidCursor)
}

func TestApprovePublishesAHeldComment(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	top := f.write("top", nil)
	f.settings(models.Settings{Policy: models.PolicyHoldAll})
	held := f.write("held reply", &top.ID)
	assert.Zero(t, f.get(top.ID).ReplyCount)

	got, err := f.s.Approve(ctx, held.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatePublished, got.State)
	assert.Equal(t, int64(1), f.get(top.ID).ReplyCount)
	assert.Equal(t, int64(2), f.count())

	created := commentstest.Only[commentscontract.CommentsCommentCreated](
		t, f.events(), commentscontract.SubjectCommentCreated)
	require.Len(t, created, 2, "created fires on publication")
	assert.Equal(t, held.ID.String(), created[1].GetCommentId())

	_, err = f.s.Approve(ctx, held.ID)
	require.ErrorIs(t, err, models.ErrAlreadyDecided)
	_, err = f.s.Reject(ctx, held.ID, false)
	require.ErrorIs(t, err, models.ErrAlreadyDecided)
	_, err = f.s.Approve(ctx, top.ID)
	require.ErrorIs(t, err, models.ErrNotFound, "never queued")
	_, err = f.s.Approve(ctx, uuid.NewV7())
	require.ErrorIs(t, err, models.ErrNotFound)

	// Approving a reported comment clears the report and leaves it up.
	require.NoError(
		t,
		f.s.Report(
			ctx,
			models.Report{CommentID: top.ID, ReporterID: uuid.NewV7(), Reason: "other"},
		),
	)
	got, err = f.s.Approve(ctx, top.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatePublished, got.State)
	assert.Equal(t, int64(2), f.count())
}

func TestRejectRemovesAndOptionallyBlocks(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	c := f.write("reported", nil)
	_, err := f.s.SetPinned(ctx, c.ID, true)
	require.NoError(t, err)
	require.NoError(
		t,
		f.s.Report(ctx, models.Report{CommentID: c.ID, ReporterID: uuid.NewV7(), Reason: "spam"}),
	)

	got, err := f.s.Reject(ctx, c.ID, true)
	require.NoError(t, err)
	assert.Equal(t, models.StateRejected, got.State)
	assert.False(t, got.Pinned)
	assert.Zero(t, f.count())
	deleted := commentstest.Only[commentscontract.CommentsCommentDeleted](
		t, f.events(), commentscontract.SubjectCommentDeleted)
	require.Len(t, deleted, 1, "a published comment rejected is removed from view")

	settings, err := f.s.GetSettings(ctx, f.channel)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{c.AuthorChannelID}, settings.BlockedChannelIDs)

	nc := f.newComment("I am back", nil)
	nc.AuthorChannelID = c.AuthorChannelID
	again, err := f.s.Create(ctx, nc)
	require.NoError(t, err)
	assert.Equal(t, models.StateHeld, again.State, "the blocked author is held")

	got, err = f.s.Reject(ctx, again.ID, false)
	require.NoError(t, err)
	assert.Equal(t, models.StateRejected, got.State)
	assert.Len(t, commentstest.Only[commentscontract.CommentsCommentDeleted](
		t, f.events(), commentscontract.SubjectCommentDeleted), 1, "a held comment never appeared")
}

func TestCountsHidePrivateVideosAndIgnoreStaleVisibility(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.write("one", nil)
	untouched := uuid.NewV7()

	now := time.Now()
	f.inTx(func(tx *sql.Tx) error { return f.s.SetVisibility(ctx, tx, f.video, true, now) })
	assert.Zero(t, f.count(), "a private video shows no activity")

	// An older "public" arriving late does not undo the newer "private".
	f.inTx(
		func(tx *sql.Tx) error { return f.s.SetVisibility(ctx, tx, f.video, false, now.Add(-time.Minute)) },
	)
	assert.Zero(t, f.count())

	f.inTx(
		func(tx *sql.Tx) error { return f.s.SetVisibility(ctx, tx, f.video, false, now.Add(time.Minute)) },
	)
	counts, err := f.s.Counts(ctx, []uuid.UUID{f.video, untouched})
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]int64{f.video: 1, untouched: 0}, counts)

	empty, err := f.s.Counts(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestDeleteVideoRemovesItsComments(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	top := f.write("top", nil)
	f.write("reply", &top.ID)
	_, err := f.s.SetRating(ctx, top.ID, uuid.NewV7(), models.RatingLike)
	require.NoError(t, err)
	require.NoError(
		t,
		f.s.Report(ctx, models.Report{CommentID: top.ID, ReporterID: uuid.NewV7(), Reason: "spam"}),
	)

	f.inTx(func(tx *sql.Tx) error { return f.s.DeleteVideo(ctx, tx, f.video) })

	_, err = f.s.Get(ctx, top.ID, nil)
	require.ErrorIs(t, err, models.ErrNotFound)
	assert.Zero(t, f.count())
	depth, err := f.s.QueueDepth(ctx)
	require.NoError(t, err)
	assert.Zero(t, depth)
}

func TestDeleteProfileRemovesTheAuthorsTrace(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	user, channel := uuid.NewV7(), uuid.NewV7()
	as := func(text string, parent *uuid.UUID) *models.Comment {
		nc := f.newComment(text, parent)
		nc.AuthorUserID, nc.AuthorChannelID = user, channel
		c, err := f.s.Create(ctx, nc)
		require.NoError(t, err)
		return c
	}

	theirs := as("mine", nil)
	others := f.write("someone else's", nil)
	reply := as("my reply", &others.ID)
	f.write("a reply to mine", &theirs.ID)
	_, err := f.s.SetRating(ctx, others.ID, user, models.RatingLike)
	require.NoError(t, err)
	require.NoError(
		t,
		f.s.Report(ctx, models.Report{CommentID: others.ID, ReporterID: user, Reason: "spam"}),
	)
	_, err = f.s.ReplaceSettings(ctx, models.Settings{
		ChannelID: channel, Policy: models.PolicyHoldAll, BlockedWords: []string{"x"},
	})
	require.NoError(t, err)
	f.settings(
		models.Settings{Policy: models.PolicyHoldAll, BlockedChannelIDs: []uuid.UUID{channel}},
	)
	held := as("held", nil)
	before := len(f.events())

	f.inTx(func(tx *sql.Tx) error {
		return f.s.DeleteProfile(ctx, tx, user, []uuid.UUID{channel}, time.Now())
	})

	gone := f.get(theirs.ID)
	assert.Equal(t, models.StateDeleted, gone.State)
	assert.Empty(t, gone.Text)
	assert.Equal(t, models.StateDeleted, f.get(reply.ID).State)
	assert.Equal(t, models.StateDeleted, f.get(held.ID).State)
	assert.Equal(t, int64(0), f.get(others.ID).ReplyCount)
	assert.Equal(t, int64(0), f.get(others.ID).Likes, "their rating is gone")
	assert.Equal(t, int64(2), f.count(), "someone else's comment and its reply to mine remain")

	deleted := commentstest.Only[commentscontract.CommentsCommentDeleted](
		t, f.events()[before:], commentscontract.SubjectCommentDeleted)
	assert.Len(t, deleted, 2, "each published comment removed is announced")

	depth, err := f.s.QueueDepth(ctx)
	require.NoError(t, err)
	assert.Zero(t, depth, "their report and their held comment left the queue")

	settings, err := f.s.GetSettings(ctx, channel)
	require.NoError(t, err)
	assert.Equal(t, models.PolicyOpen, settings.Policy, "their channel's settings are gone")
	assert.Empty(t, settings.BlockedWords)
	settings, err = f.s.GetSettings(ctx, f.channel)
	require.NoError(t, err)
	assert.Empty(t, settings.BlockedChannelIDs, "and so are blocks naming them")

	_, err = f.s.SetRating(ctx, others.ID, user, models.RatingLike)
	require.ErrorIs(t, err, models.ErrErased)
	require.ErrorIs(
		t,
		f.s.Report(ctx, models.Report{CommentID: others.ID, ReporterID: user, Reason: "spam"}),
		models.ErrErased,
	)
	_, err = f.s.Create(ctx, models.NewComment{
		VideoID:         f.video,
		VideoChannelID:  f.channel,
		AuthorChannelID: channel,
		AuthorUserID:    user,
		Text:            "x",
	})
	require.ErrorIs(t, err, models.ErrErased)

	// Nothing to delete is fine.
	f.inTx(
		func(tx *sql.Tx) error { return f.s.DeleteProfile(ctx, tx, uuid.NewV7(), nil, time.Now()) },
	)
}

func TestStoreFailuresAreReported(t *testing.T) {
	f := newFixture(t)
	c := f.write("c", nil)
	require.NoError(t, f.db.Close())
	ctx := context.Background()
	id := uuid.NewV7()

	_, err := f.s.Create(ctx, f.newComment("x", nil))
	require.Error(t, err)
	_, err = f.s.Get(ctx, c.ID, nil)
	require.Error(t, err)
	_, err = f.s.ListThread(ctx, models.ThreadQuery{VideoID: id, Limit: 1})
	require.Error(t, err)
	_, err = f.s.ListReplies(ctx, id, "", 1, nil)
	require.Error(t, err)
	_, err = f.s.Edit(ctx, id, "x")
	require.Error(t, err)
	require.Error(t, f.s.Delete(ctx, id))
	_, err = f.s.SetRating(ctx, id, id, models.RatingLike)
	require.Error(t, err)
	_, err = f.s.SetPinned(ctx, id, true)
	require.Error(t, err)
	_, err = f.s.SetHearted(ctx, id, true)
	require.Error(t, err)
	_, err = f.s.Counts(ctx, []uuid.UUID{id})
	require.Error(t, err)
	_, err = f.s.GetSettings(ctx, id)
	require.Error(t, err)
	_, err = f.s.ReplaceSettings(ctx, models.Settings{ChannelID: id, Policy: models.PolicyOpen})
	require.Error(t, err)
	require.Error(t, f.s.Report(ctx, models.Report{CommentID: id, ReporterID: id, Reason: "spam"}))
	_, err = f.s.Queue(ctx, id, nil, "", 1)
	require.Error(t, err)
	_, err = f.s.Approve(ctx, id)
	require.Error(t, err)
	_, err = f.s.Reject(ctx, id, false)
	require.Error(t, err)
	_, err = f.s.QueueDepth(ctx)
	require.Error(t, err)
}
