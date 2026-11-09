package services_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/video"
	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/services"
	"github.com/franco-grobler/streamy-backend/internal/video/videotest"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// music is a category the seed migration creates.
var music = uuid.MustParse("01928000-0000-7000-8000-000000000003")

func ptr[T any](v T) *T { return &v }

func TestNewRequiresDependencies(t *testing.T) {
	_, err := services.New(nil, nil, services.Ports{}, video.Config{})
	assert.Error(t, err)
}

func TestCreateVideoOpensAnUploadSession(t *testing.T) {
	e := videotest.New(t)
	owner := uuid.NewV7()
	channel := e.Users.Give(owner)

	v, up, err := e.Service.CreateVideo(t.Context(), owner, models.NewVideo{
		Title:       "Cats",
		Description: "Many cats",
		CategoryID:  &music,
		Tags:        []string{"cats", "pets", "cats"},
		Filename:    "cats.mp4",
		SizeBytes:   10,
		ContentType: "video/mp4",
	})
	require.NoError(t, err)

	assert.Equal(t, channel, v.ChannelID, "attributed to the caller's channel")
	assert.Equal(t, owner, v.OwnerID)
	assert.Equal(t, models.StatusUploading, v.Status, "a session is open against it")
	assert.Equal(t, models.VisibilityPrivate, v.Visibility)
	assert.Equal(t, []string{"cats", "pets"}, v.Tags, "duplicate tags collapse")

	assert.Equal(t, models.UploadOpen, up.Status)
	assert.Equal(t, blob.Keys.Source(v.ID.String()), up.ObjectKey)
	assert.Equal(t, int64(4), up.PartSize)
	assert.Equal(t, 3, up.PartCount, "ten bytes in four-byte parts")
	require.Len(t, up.Presigned, 3)
	assert.Equal(t, e.Clock.Now().Add(video.DefaultSessionTTL), up.ExpiresAt)

	stored, err := e.Service.GetVideo(t.Context(), v.ID)
	require.NoError(t, err)
	assert.Equal(t, v.Title, stored.Title)
	assert.Equal(t, "Many cats", stored.Description)
	assert.Equal(t, &music, stored.CategoryID)
	assert.Equal(t, "cats.mp4", stored.Filename)
	assert.Equal(t, "video/mp4", stored.ContentType)
}

func TestCreateVideoFailures(t *testing.T) {
	e := videotest.New(t)
	owner := uuid.NewV7()

	_, _, err := e.Service.CreateVideo(
		t.Context(),
		owner,
		models.NewVideo{Title: "t", SizeBytes: 1},
	)
	assert.ErrorIs(t, err, models.ErrNoChannel, "a user without a channel")

	e.Users.Err = status.Error(codes.NotFound, "no such user")
	_, _, err = e.Service.CreateVideo(t.Context(), owner, models.NewVideo{Title: "t", SizeBytes: 1})
	assert.ErrorIs(t, err, models.ErrNoChannel, "an unknown user has no channel either")

	e.Users.Err = status.Error(codes.Unavailable, "down")
	_, _, err = e.Service.CreateVideo(t.Context(), owner, models.NewVideo{Title: "t", SizeBytes: 1})
	assert.ErrorIs(t, err, models.ErrUnavailable)
	e.Users.Err = nil

	e.Users.Give(owner)
	_, _, err = e.Service.CreateVideo(t.Context(), owner, models.NewVideo{
		Title: "t", SizeBytes: 1, CategoryID: ptr(uuid.NewV7()),
	})
	var invalid *models.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "categoryId", invalid.Field)

	assert.Zero(t, e.Count(t, `select count(*) from video.videos`), "nothing was created")
}

func TestPartLayoutGrowsForLargeFiles(t *testing.T) {
	e := videotest.New(t)
	_, _, up := e.Draft(t, 100_000)

	assert.Equal(t, video.MaxParts, up.PartCount, "no more parts than the store allows")
	assert.Equal(t, int64(10), up.PartSize)
	assert.Len(t, up.Presigned, video.DefaultPresignBatch, "URLs are issued a batch at a time")
}

func TestListVideosRespectsVisibility(t *testing.T) {
	e := videotest.New(t)
	owner, published := e.Published(t)
	_, private := e.Published(t)
	_, err := e.Service.SetVisibility(t.Context(), private.ID, models.VisibilityPrivate)
	require.NoError(t, err)
	stranger := uuid.NewV7()
	_, draftVideo, _ := e.Draft(t, 4)
	draft := draftVideo.ID
	_, _, err = e.Service.CreateVideo(
		t.Context(),
		owner,
		models.NewVideo{Title: "mine", SizeBytes: 4},
	)
	require.NoError(t, err)

	ids := func(videos []*models.Video) []uuid.UUID {
		out := make([]uuid.UUID, 0, len(videos))
		for _, v := range videos {
			out = append(out, v.ID)
		}
		return out
	}

	page, more, err := e.Service.ListVideos(t.Context(), models.VideoFilter{Limit: 10})
	require.NoError(t, err)
	assert.False(t, more)
	assert.Equal(
		t,
		[]uuid.UUID{published.ID},
		ids(page),
		"anonymous viewers see public, published videos",
	)

	page, _, err = e.Service.ListVideos(
		t.Context(),
		models.VideoFilter{Limit: 10, Viewer: &stranger},
	)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{published.ID}, ids(page))
	assert.NotContains(t, ids(page), draft)

	page, _, err = e.Service.ListVideos(t.Context(), models.VideoFilter{
		Limit: 10, Viewer: &owner, ChannelID: &published.ChannelID,
	})
	require.NoError(t, err)
	assert.Len(t, page, 2, "the owner sees their own draft too")
	assert.Equal(t, published.ID, page[1].ID, "newest first")

	page, _, err = e.Service.ListVideos(t.Context(), models.VideoFilter{
		Limit: 10, Viewer: &owner, Status: ptr(models.StatusUploading),
	})
	require.NoError(t, err)
	assert.Len(t, page, 1, "the owner filters their own by status")

	page, _, err = e.Service.ListVideos(t.Context(), models.VideoFilter{
		Limit: 10, Viewer: &stranger, Status: ptr(models.StatusUploading),
	})
	require.NoError(t, err)
	assert.Empty(t, page, "others see published only, whatever status they ask for")

	page, _, err = e.Service.ListVideos(
		t.Context(),
		models.VideoFilter{Limit: 10, CategoryID: &music},
	)
	require.NoError(t, err)
	assert.Empty(t, page)
}

func TestListVideosPages(t *testing.T) {
	e := videotest.New(t)
	var want []uuid.UUID
	for range 3 {
		_, v := e.Published(t)
		want = append([]uuid.UUID{v.ID}, want...)
	}

	var got []uuid.UUID
	filter := models.VideoFilter{Limit: 2}
	for {
		page, more, err := e.Service.ListVideos(t.Context(), filter)
		require.NoError(t, err)
		for _, v := range page {
			got = append(got, v.ID)
		}
		if !more {
			break
		}
		filter.After = &page[len(page)-1].ID
	}

	assert.Equal(t, want, got, "every video once, newest first")
}

// ageRestricted publishes a video and marks it age-restricted.
func ageRestricted(t *testing.T, e *videotest.Env) (uuid.UUID, *models.Video) {
	t.Helper()

	owner, v := e.Published(t)
	v, err := e.Service.UpdateVideo(t.Context(), v.ID, models.VideoPatch{AgeRestricted: ptr(true)})
	require.NoError(t, err)
	require.True(t, v.AgeRestricted)

	return owner, v
}

func TestAgeRestrictionIsSetAndAnnounced(t *testing.T) {
	e := videotest.New(t)
	owner := uuid.NewV7()
	e.Users.Give(owner)

	created, _, err := e.Service.CreateVideo(t.Context(), owner, models.NewVideo{
		Title: "Flagged", Filename: "f.mp4", SizeBytes: 4, AgeRestricted: true,
	})
	require.NoError(t, err)
	assert.True(t, created.AgeRestricted)
	read, err := e.Service.GetVideo(t.Context(), created.ID)
	require.NoError(t, err)
	assert.True(t, read.AgeRestricted, "stored on create")

	_, v := e.Published(t)
	published := e.Events(t, videocontract.SubjectPublished)
	require.NotEmpty(t, published)
	var announced videocontract.VideoPublished
	videotest.Decode(t, published[len(published)-1], &announced)
	assert.False(t, announced.GetAgeRestricted())

	updated, err := e.Service.UpdateVideo(t.Context(), v.ID,
		models.VideoPatch{AgeRestricted: ptr(true)})
	require.NoError(t, err)
	assert.True(t, updated.AgeRestricted)

	events := e.Events(t, videocontract.SubjectUpdated)
	require.Len(t, events, 1)
	var payload videocontract.VideoUpdated
	videotest.Decode(t, events[0], &payload)
	assert.Equal(t, []videocontract.VideoField{
		videocontract.VideoField_VIDEO_FIELD_AGE_RESTRICTED,
	}, payload.GetChangedFields())
	assert.True(t, payload.GetAgeRestricted())

	_, err = e.Service.UpdateVideo(t.Context(), v.ID, models.VideoPatch{AgeRestricted: ptr(true)})
	require.NoError(t, err)
	assert.Len(t, e.Events(t, videocontract.SubjectUpdated), 1, "no change, no event")

	_, err = e.Service.UpdateVideo(t.Context(), v.ID, models.VideoPatch{Title: ptr("Renamed")})
	require.NoError(t, err)
	events = e.Events(t, videocontract.SubjectUpdated)
	require.Len(t, events, 2)
	videotest.Decode(t, events[1], &payload)
	assert.True(t, payload.GetAgeRestricted(), "carried whether or not it changed")

	_, err = e.Service.UpdateVideo(t.Context(), v.ID, models.VideoPatch{AgeRestricted: ptr(false)})
	require.NoError(t, err)
	read, err = e.Service.GetVideo(t.Context(), v.ID)
	require.NoError(t, err)
	assert.False(t, read.AgeRestricted, "and lifted again")

	// A video published while age-restricted says so on video.published.
	_, ready := e.Ready(t)
	_, err = e.Service.UpdateVideo(
		t.Context(),
		ready.ID,
		models.VideoPatch{AgeRestricted: ptr(true)},
	)
	require.NoError(t, err)
	_, err = e.Service.PublishVideo(t.Context(), ready.ID, models.PublishRequest{})
	require.NoError(t, err)
	published = e.Events(t, videocontract.SubjectPublished)
	videotest.Decode(t, published[len(published)-1], &announced)
	assert.Equal(t, ready.ID.String(), announced.GetVideoId())
	assert.True(t, announced.GetAgeRestricted())
}

func TestListVideosAppliesRestrictedMode(t *testing.T) {
	e := videotest.New(t)
	owner, flagged := ageRestricted(t, e)
	_, plain := e.Published(t)
	restricted, open, unknown := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	e.Users.Restrict(restricted)
	e.Users.Restrict(owner)
	e.Users.NoProfile(unknown)

	ids := func(f models.VideoFilter) []uuid.UUID {
		t.Helper()
		f.Limit = 10
		page, _, err := e.Service.ListVideos(t.Context(), f)
		require.NoError(t, err)
		out := make([]uuid.UUID, 0, len(page))
		for _, v := range page {
			out = append(out, v.ID)
		}
		return out
	}
	both := []uuid.UUID{plain.ID, flagged.ID}

	assert.Equal(t, both, ids(models.VideoFilter{}), "anonymous viewers have no preference")
	assert.Zero(t, e.Users.PrefsCalls(), "and users is not asked")

	assert.Equal(t, both, ids(models.VideoFilter{Viewer: &open}))
	assert.Equal(t, 1, e.Users.PrefsCalls())

	assert.Equal(t, []uuid.UUID{plain.ID}, ids(models.VideoFilter{Viewer: &restricted}))
	assert.Equal(t, []uuid.UUID{plain.ID}, ids(models.VideoFilter{Viewer: &unknown}),
		"a viewer users holds no profile for is treated as restricted")

	calls := e.Users.PrefsCalls()
	assert.Equal(t, both, ids(models.VideoFilter{Viewer: &owner}),
		"an owner sees their own videos, restricted mode or not")
	assert.Equal(t, calls, e.Users.PrefsCalls(), "without asking users")

	assert.Equal(t, []uuid.UUID{plain.ID},
		ids(models.VideoFilter{Viewer: &restricted, ChannelID: &plain.ChannelID}))
	assert.Equal(t, calls, e.Users.PrefsCalls(),
		"a page with no age-restricted video does not ask users")

	e.Users.PrefsErr = status.Error(codes.Unavailable, "down")
	assert.Equal(t, []uuid.UUID{plain.ID}, ids(models.VideoFilter{Viewer: &open}),
		"restricted mode fails safe")
}

func TestListVideosInRestrictedModeKeepsPagesFull(t *testing.T) {
	e := videotest.New(t)
	_, older := e.Published(t)
	_, flagged := ageRestricted(t, e)
	viewer := uuid.NewV7()
	e.Users.Restrict(viewer)

	page, more, err := e.Service.ListVideos(t.Context(),
		models.VideoFilter{Limit: 1, Viewer: &viewer})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(
		t,
		older.ID,
		page[0].ID,
		"the newest is age-restricted, so the next one fills the page",
	)
	assert.False(t, more)
	assert.NotEqual(t, flagged.ID, page[0].ID)
}

func TestGetVideosByID(t *testing.T) {
	e := videotest.New(t)
	_, a := e.Published(t)
	_, b, _ := e.Draft(t, 4)

	videos, err := e.Service.GetVideosByID(t.Context(), []uuid.UUID{a.ID, b.ID, uuid.NewV7()})
	require.NoError(t, err)
	assert.Len(t, videos, 2, "the unknown id is absent")

	videos, err = e.Service.GetVideosByID(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, videos)

	e.Service.RecordHydration(t.Context(), 3)
}

func TestUpdateVideoPublishesChangedFields(t *testing.T) {
	e := videotest.New(t)
	_, v, _ := e.Draft(t, 4)

	updated, err := e.Service.UpdateVideo(t.Context(), v.ID, models.VideoPatch{
		Title:       ptr("New title"),
		Description: ptr("words"),
		CategoryID:  &music,
		Tags:        ptr([]string{"a", "a", "b"}),
	})
	require.NoError(t, err)
	assert.Equal(t, "New title", updated.Title)
	assert.Equal(t, []string{"a", "b"}, updated.Tags)

	events := e.Events(t, videocontract.SubjectUpdated)
	require.Len(t, events, 1)
	var payload videocontract.VideoUpdated
	videotest.Decode(t, events[0], &payload)
	assert.ElementsMatch(t, []videocontract.VideoField{
		videocontract.VideoField_VIDEO_FIELD_TITLE,
		videocontract.VideoField_VIDEO_FIELD_DESCRIPTION,
		videocontract.VideoField_VIDEO_FIELD_CATEGORY,
		videocontract.VideoField_VIDEO_FIELD_TAGS,
	}, payload.GetChangedFields())
	assert.Equal(t, music.String(), payload.GetCategoryId())

	_, err = e.Service.UpdateVideo(t.Context(), v.ID, models.VideoPatch{
		Title: ptr("New title"), Tags: ptr([]string{"a", "b"}), CategoryID: &music,
	})
	require.NoError(t, err)
	assert.Len(
		t,
		e.Events(t, videocontract.SubjectUpdated),
		1,
		"an update that changes nothing announces nothing",
	)

	_, err = e.Service.UpdateVideo(t.Context(), uuid.NewV7(), models.VideoPatch{Title: ptr("x")})
	assert.ErrorIs(t, err, models.ErrNotFound)

	_, err = e.Service.UpdateVideo(
		t.Context(),
		v.ID,
		models.VideoPatch{CategoryID: ptr(uuid.NewV7())},
	)
	var invalid *models.InvalidError
	assert.ErrorAs(t, err, &invalid)
}

func TestPublishReadyVideoNow(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Ready(t)

	published, err := e.Service.PublishVideo(t.Context(), v.ID, models.PublishRequest{})
	require.NoError(t, err)

	assert.Equal(t, models.StatusPublished, published.Status)
	assert.Equal(
		t,
		models.VisibilityPublic,
		published.Visibility,
		"a private draft publishes as public",
	)
	require.NotNil(t, published.PublishedAt)
	assert.Equal(t, e.Clock.Now(), *published.PublishedAt)
	assert.False(t, published.PublishRequested)

	events := e.Events(t, videocontract.SubjectPublished)
	require.Len(t, events, 1)
	var payload videocontract.VideoPublished
	videotest.Decode(t, events[0], &payload)
	assert.Equal(t, v.ID.String(), payload.GetVideoId())
	assert.Equal(t, v.ChannelID.String(), payload.GetChannelId())
	assert.Equal(t, int32(42), payload.GetDurationSeconds())
	assert.Equal(t, videocontract.Visibility_VISIBILITY_PUBLIC, payload.GetVisibility())
	assert.Empty(t, e.Events(t, videocontract.SubjectVisibilityChanged),
		"publication carries visibility; nothing else had seen the video")

	again, err := e.Service.PublishVideo(t.Context(), v.ID, models.PublishRequest{})
	require.NoError(t, err)
	assert.Equal(t, models.StatusPublished, again.Status)
	assert.Len(t, e.Events(t, videocontract.SubjectPublished), 1, "publishing twice is a no-op")
}

func TestPublishWithVisibility(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Ready(t)

	published, err := e.Service.PublishVideo(t.Context(), v.ID, models.PublishRequest{
		Visibility: ptr(models.VisibilityUnlisted),
	})
	require.NoError(t, err)
	assert.Equal(t, models.VisibilityUnlisted, published.Visibility)

	// Publishing an already published video with a new visibility changes it.
	changed, err := e.Service.PublishVideo(t.Context(), v.ID, models.PublishRequest{
		Visibility: ptr(models.VisibilityPublic),
	})
	require.NoError(t, err)
	assert.Equal(t, models.VisibilityPublic, changed.Visibility)
	assert.Len(t, e.Events(t, videocontract.SubjectVisibilityChanged), 1)
}

func TestPublishBeforeReadyWaitsForTheEncode(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)

	awaiting, err := e.Service.PublishVideo(t.Context(), v.ID, models.PublishRequest{})
	require.NoError(t, err)
	assert.Equal(t, models.StatusUploaded, awaiting.Status, "not yet: the video is not encoded")
	assert.True(t, awaiting.PublishRequested)
	assert.Nil(t, awaiting.ScheduledAt)
	assert.Empty(t, e.Events(t, videocontract.SubjectPublished))

	videotest.Apply(
		t,
		e,
		transcodecontract.SubjectJobCompleted,
		&transcodecontract.TranscodeJobCompleted{
			VideoId: v.ID.String(), DurationSeconds: 9,
		},
		e.Service.OnJobCompleted,
	)

	done, err := e.Service.GetVideo(t.Context(), v.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatusPublished, done.Status, "published as soon as encoding completed")
	assert.Equal(t, int32(9), done.Duration)
	assert.Len(t, e.Events(t, videocontract.SubjectPublished), 1)
}

func TestScheduledPublication(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Ready(t)
	at := e.Clock.Now().Add(time.Hour)

	scheduled, err := e.Service.PublishVideo(
		t.Context(),
		v.ID,
		models.PublishRequest{ScheduledAt: &at},
	)
	require.NoError(t, err)
	assert.Equal(t, models.StatusReady, scheduled.Status, "ready and still invisible")
	require.NotNil(t, scheduled.ScheduledAt)
	assert.Equal(t, at, *scheduled.ScheduledAt)

	n, err := e.Service.SweepScheduled(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n, "not yet due")

	e.Clock.Advance(time.Hour)
	n, err = e.Service.SweepScheduled(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	done, err := e.Service.GetVideo(t.Context(), v.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatusPublished, done.Status)
	assert.Nil(t, done.ScheduledAt)
	assert.Len(t, e.Events(t, videocontract.SubjectPublished), 1)

	n, err = e.Service.SweepScheduled(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n, "a published video is not swept again")
}

// A schedule in the past is now.
func TestPublishWithAPastScheduleIsImmediate(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Ready(t)
	past := e.Clock.Now().Add(-time.Minute)

	published, err := e.Service.PublishVideo(
		t.Context(),
		v.ID,
		models.PublishRequest{ScheduledAt: &past},
	)
	require.NoError(t, err)
	assert.Equal(t, models.StatusPublished, published.Status)
}

// A schedule that passes while the encode is still running publishes on
// completion; one still in the future waits for the sweep.
func TestCompletionHonoursTheSchedule(t *testing.T) {
	e := videotest.New(t)
	_, early := e.Uploaded(t)
	_, late := e.Uploaded(t)
	soon, later := e.Clock.Now().Add(time.Minute), e.Clock.Now().Add(time.Hour)

	_, err := e.Service.PublishVideo(
		t.Context(),
		early.ID,
		models.PublishRequest{ScheduledAt: &soon},
	)
	require.NoError(t, err)
	_, err = e.Service.PublishVideo(
		t.Context(),
		late.ID,
		models.PublishRequest{ScheduledAt: &later},
	)
	require.NoError(t, err)

	e.Clock.Advance(2 * time.Minute)
	for _, v := range []*models.Video{early, late} {
		videotest.Apply(
			t,
			e,
			transcodecontract.SubjectJobCompleted,
			&transcodecontract.TranscodeJobCompleted{
				VideoId: v.ID.String(),
			},
			e.Service.OnJobCompleted,
		)
	}

	got, err := e.Service.GetVideo(t.Context(), early.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatusPublished, got.Status)

	got, err = e.Service.GetVideo(t.Context(), late.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatusReady, got.Status)
}

func TestPublishConflicts(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)
	videotest.Apply(t, e, transcodecontract.SubjectJobFailed, &transcodecontract.TranscodeJobFailed{
		VideoId: v.ID.String(), Reason: "bad codec",
	}, e.Service.OnJobFailed)

	_, err := e.Service.PublishVideo(t.Context(), v.ID, models.PublishRequest{})
	var conflict *models.ConflictError
	assert.ErrorAs(t, err, &conflict, "a failed encode cannot be published")

	_, published := e.Published(t)
	later := e.Clock.Now().Add(time.Hour)
	_, err = e.Service.PublishVideo(
		t.Context(),
		published.ID,
		models.PublishRequest{ScheduledAt: &later},
	)
	assert.ErrorAs(t, err, &conflict, "a published video cannot be scheduled")

	_, err = e.Service.PublishVideo(t.Context(), uuid.NewV7(), models.PublishRequest{})
	assert.ErrorIs(t, err, models.ErrNotFound)
}

func TestSetVisibilityAnnouncesBothDirections(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Published(t)

	hidden, err := e.Service.SetVisibility(t.Context(), v.ID, models.VisibilityPrivate)
	require.NoError(t, err)
	assert.Equal(t, models.VisibilityPrivate, hidden.Visibility)

	_, err = e.Service.SetVisibility(t.Context(), v.ID, models.VisibilityPrivate)
	require.NoError(t, err)

	_, err = e.Service.SetVisibility(t.Context(), v.ID, models.VisibilityPublic)
	require.NoError(t, err)

	events := e.Events(t, videocontract.SubjectVisibilityChanged)
	require.Len(t, events, 2, "hiding and showing are announced; an unchanged value is not")

	var first, second videocontract.VideoVisibilityChanged
	videotest.Decode(t, events[0], &first)
	videotest.Decode(t, events[1], &second)
	assert.Equal(t, videocontract.Visibility_VISIBILITY_PUBLIC, first.GetPrevious())
	assert.Equal(t, videocontract.Visibility_VISIBILITY_PRIVATE, first.GetCurrent())
	assert.Equal(t, videocontract.Visibility_VISIBILITY_PRIVATE, second.GetPrevious())
	assert.Equal(t, videocontract.Visibility_VISIBILITY_PUBLIC, second.GetCurrent())
	assert.Equal(t, v.ChannelID.String(), first.GetChannelId())
}

func TestSetVisibilityOnAnUnpublishedVideoIsSilent(t *testing.T) {
	e := videotest.New(t)
	_, v, _ := e.Draft(t, 4)

	got, err := e.Service.SetVisibility(t.Context(), v.ID, models.VisibilityUnlisted)
	require.NoError(t, err)
	assert.Equal(t, models.VisibilityUnlisted, got.Visibility)
	assert.Empty(t, e.Events(t, videocontract.SubjectVisibilityChanged),
		"nobody but the owner can see it, so nothing is cached elsewhere")

	_, err = e.Service.SetVisibility(t.Context(), uuid.NewV7(), models.VisibilityPublic)
	assert.ErrorIs(t, err, models.ErrNotFound)
}

func TestDeleteVideoRemovesRowsThenObjects(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Published(t)
	ctx := t.Context()

	captionKey := blob.Keys.Caption(v.ID.String(), "en")
	_, err := e.Store.Put(ctx, captionKey, bytesReader("WEBVTT"),
		blob.PutOptions{ContentType: "text/vtt"})
	require.NoError(t, err)
	_, err = e.Service.CreateCaption(
		ctx,
		v.ID,
		models.Caption{Language: "en", ObjectKey: captionKey},
	)
	require.NoError(t, err)

	require.NoError(t, e.Service.DeleteVideo(ctx, v.ID))

	_, err = e.Service.GetVideo(ctx, v.ID)
	assert.ErrorIs(t, err, models.ErrNotFound)
	assert.Zero(t, e.Count(t, `select count(*) from video.captions`), "derived rows cascade")
	assert.Zero(
		t,
		e.Count(t, `select count(*) from video.object_deletions`),
		"the queue was drained",
	)

	for _, key := range []string{blob.Keys.Source(v.ID.String()), captionKey} {
		_, err := e.Store.Stat(ctx, key)
		assert.ErrorIs(t, err, blob.ErrNotFound, key)
	}

	events := e.Events(t, videocontract.SubjectDeleted)
	require.Len(t, events, 1)
	var payload videocontract.VideoDeleted
	videotest.Decode(t, events[0], &payload)
	assert.Equal(t, v.ID.String(), payload.GetVideoId())
	assert.Equal(t, v.ChannelID.String(), payload.GetChannelId())

	assert.ErrorIs(t, e.Service.DeleteVideo(ctx, v.ID), models.ErrNotFound)
}

// Deleting a video mid-upload aborts its multipart upload.
func TestDeleteVideoAbortsAnOpenUpload(t *testing.T) {
	e := videotest.New(t)
	_, v, up := e.Draft(t, 8)
	e.PutParts(t, up, []byte("01234567"))

	require.NoError(t, e.Service.DeleteVideo(t.Context(), v.ID))

	_, err := e.Store.ListParts(t.Context(), up.ObjectKey, blob.UploadID(up.MultipartID))
	assert.Error(t, err, "the parts are gone")
}

func TestTranscodeStatus(t *testing.T) {
	e := videotest.New(t)
	_, v, _ := e.Draft(t, 4)

	_, err := e.Service.TranscodeStatus(t.Context(), v.ID)
	assert.ErrorIs(t, err, models.ErrNotFound, "no job yet")

	job := &transcodecontract.JobStatus{
		JobId:    uuid.NewV7().String(),
		VideoId:  v.ID.String(),
		Progress: 0.5,
	}
	e.Transcode.SetJob(v.ID, job)
	got, err := e.Service.TranscodeStatus(t.Context(), v.ID)
	require.NoError(t, err)
	assert.Equal(t, job.GetJobId(), got.GetJobId())

	e.Transcode.Err = status.Error(codes.NotFound, "no job")
	_, err = e.Service.TranscodeStatus(t.Context(), v.ID)
	assert.ErrorIs(t, err, models.ErrNotFound)

	e.Transcode.Err = errors.New("connection refused")
	_, err = e.Service.TranscodeStatus(t.Context(), v.ID)
	assert.ErrorIs(t, err, models.ErrUnavailable)
}

func TestListCategories(t *testing.T) {
	e := videotest.New(t)

	categories, err := e.Service.ListCategories(t.Context())
	require.NoError(t, err)
	require.Len(t, categories, 15)
	assert.Equal(t, "film-animation", categories[0].Slug)
	assert.Equal(t, music, categories[2].ID)
	for i, c := range categories {
		assert.Equal(t, i+1, c.Position, c.Slug)
	}
}

// Queries against a closed database fail rather than hang or panic.
func TestDatabaseFailures(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Published(t)
	require.NoError(t, e.DB.Close())
	ctx := context.Background()
	id := v.ID

	_, err := e.Service.GetVideo(ctx, id)
	assert.Error(t, err)
	_, _, err = e.Service.ListVideos(ctx, models.VideoFilter{Limit: 1})
	assert.Error(t, err)
	_, err = e.Service.GetVideosByID(ctx, []uuid.UUID{id})
	assert.Error(t, err)
	_, err = e.Service.ListCategories(ctx)
	assert.Error(t, err)
	_, err = e.Service.UpdateVideo(ctx, id, models.VideoPatch{CategoryID: &music})
	assert.Error(t, err)
	_, err = e.Service.PublishVideo(ctx, id, models.PublishRequest{})
	assert.Error(t, err)
	_, err = e.Service.ListCaptions(ctx, id)
	assert.Error(t, err)
	_, err = e.Service.ListThumbnails(ctx, id)
	assert.Error(t, err)
	_, err = e.Service.SweepScheduled(ctx)
	assert.Error(t, err)
	_, err = e.Service.SweepAbandoned(ctx)
	assert.Error(t, err)
	_, err = e.Service.SweepDeletions(ctx)
	assert.Error(t, err)
	_, err = e.Service.FindUpload(ctx, id)
	assert.Error(t, err)
	_, err = e.Service.CreateUpload(ctx, uuid.NewV7(), models.NewUpload{VideoID: id, SizeBytes: 1})
	assert.Error(t, err)
	e.Users.Give(v.OwnerID)
	_, _, err = e.Service.CreateVideo(ctx, v.OwnerID, models.NewVideo{Title: "t", SizeBytes: 1})
	assert.Error(t, err)
}
