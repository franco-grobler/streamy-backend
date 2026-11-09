package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/blob"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

type catalogueFixture struct {
	cat       *Catalogue
	video     *fakeVideo
	transcode *fakeTranscode
	blob      *blob.Local
	clock     *clock
}

func newCatalogueFixture(t *testing.T) *catalogueFixture {
	t.Helper()
	store, _ := localSigner(t)
	f := &catalogueFixture{
		video:     newFakeVideo(),
		transcode: &fakeTranscode{sets: map[string]*transcodecontract.GetRenditionsResponse{}},
		blob:      store,
		clock:     newClock(),
	}
	f.cat = NewCatalogue(testConfig(), f.video, f.transcode, store, NewMetrics(), f.clock.now)

	return f
}

func TestAccessIsAskedEveryTime(t *testing.T) {
	f := newCatalogueFixture(t)
	ctx := context.Background()
	id := uuid.NewV7()
	f.video.add(id, videocontract.Visibility_VISIBILITY_PUBLIC, true, 60)

	for range 3 {
		meta, err := f.cat.Access(ctx, nil, id)
		require.NoError(t, err)
		assert.Equal(t, "A video", meta.GetTitle())
	}
	assert.Equal(t, 3, f.video.checks, "visibility is never cached")
	assert.Equal(t, 1, f.video.lookups, "metadata is")

	// Made private: refused at once, cache or no cache.
	f.video.setVisible(id, false)
	f.video.videos[id.String()].Visibility = videocontract.Visibility_VISIBILITY_PRIVATE
	f.cat.InvalidateVideo(id)
	_, err := f.cat.Access(ctx, nil, id)
	assert.ErrorIs(t, err, ErrNoVideo)
}

func TestAccessRefusals(t *testing.T) {
	f := newCatalogueFixture(t)
	ctx := context.Background()

	_, err := f.cat.Access(ctx, nil, uuid.NewV7())
	assert.ErrorIs(t, err, ErrNoVideo, "an unknown video")

	unpublished := uuid.NewV7()
	f.video.add(unpublished, videocontract.Visibility_VISIBILITY_PUBLIC, false, 60)
	_, err = f.cat.Access(ctx, nil, unpublished)
	assert.ErrorIs(t, err, ErrForbidden, "exists, but not for this caller")

	// Age-restricted and refused: restricted mode, so a player can say why.
	restricted := uuid.NewV7()
	f.video.add(restricted, videocontract.Visibility_VISIBILITY_PUBLIC, false, 60)
	f.video.videos[restricted.String()].AgeRestricted = true
	f.video.videos[restricted.String()].Status = videocontract.Status_STATUS_PUBLISHED
	_, err = f.cat.Access(ctx, nil, restricted)
	assert.ErrorIs(t, err, ErrAgeRestricted)

	// Age-restricted but not yet published: the plain refusal.
	f.video.videos[unpublished.String()].AgeRestricted = true
	f.cat.InvalidateVideo(unpublished)
	_, err = f.cat.Access(ctx, nil, unpublished)
	assert.ErrorIs(t, err, ErrForbidden)

	viewer := uuid.NewV7()
	f.video.err = errors.New("video is down")
	_, err = f.cat.Access(ctx, &viewer, unpublished)
	assert.ErrorIs(t, err, ErrUnavailable)

	// Metadata failing degrades rather than refuses.
	f.video.err = nil
	ok := uuid.NewV7()
	f.video.add(ok, videocontract.Visibility_VISIBILITY_PUBLIC, true, 60)
	f.video.metadataErr = errors.New("down")
	meta, err := f.cat.Access(ctx, nil, ok)
	require.NoError(t, err)
	assert.Nil(t, meta)
}

func TestRenditionsAreCachedUntilInvalidated(t *testing.T) {
	f := newCatalogueFixture(t)
	ctx := context.Background()
	id := uuid.NewV7()

	_, err := f.cat.Renditions(ctx, id)
	require.ErrorIs(t, err, ErrNoRenditions)

	f.transcode.sets[id.String()] = renditionSet(id, "job-1")
	for range 3 {
		set, err := f.cat.Renditions(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, "job-1", set.GetJobId())
	}
	assert.Equal(t, 2, f.transcode.calls, "an empty answer is not cached, a set is")

	f.transcode.sets[id.String()] = renditionSet(id, "job-2")
	f.cat.InvalidateRenditions(id)
	set, err := f.cat.Renditions(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "job-2", set.GetJobId())

	// The TTL bounds staleness where no event arrives.
	f.transcode.sets[id.String()] = renditionSet(id, "job-3")
	f.clock.advance(2 * time.Minute)
	set, err = f.cat.Renditions(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "job-3", set.GetJobId())

	f.transcode.err = errors.New("down")
	_, err = f.cat.Renditions(ctx, uuid.NewV7())
	require.Error(t, err)
}

func TestTextAndCaptions(t *testing.T) {
	f := newCatalogueFixture(t)
	ctx := context.Background()
	id := uuid.NewV7()
	vid := id.String()

	_, err := f.cat.Text(ctx, id, "job", blob.Keys.Master(vid))
	require.Error(t, err)

	for key, body := range map[string]string{
		blob.Keys.Master(vid):            "#EXTM3U\n",
		blob.Keys.Caption(vid, "en"):     "WEBVTT",
		blob.Keys.Caption(vid, "pt-BR"):  "WEBVTT",
		"captions/" + vid + "/notes.txt": "not a track",
	} {
		_, err := f.blob.Put(ctx, key, strings.NewReader(body), blob.PutOptions{Size: -1})
		require.NoError(t, err)
	}

	text, err := f.cat.Text(ctx, id, "job", blob.Keys.Master(vid))
	require.NoError(t, err)
	assert.Equal(t, "#EXTM3U\n", text)
	require.NoError(t, f.blob.Delete(ctx, blob.Keys.Master(vid)))
	text, err = f.cat.Text(ctx, id, "job", blob.Keys.Master(vid))
	require.NoError(t, err, "served from the cache")
	assert.Equal(t, "#EXTM3U\n", text)

	captions := f.cat.Captions(ctx, id)
	require.Len(t, captions, 2)
	assert.Equal(t, "en", captions[0].Language)
	assert.Equal(t, "pt-BR", captions[1].Language)
	assert.Len(t, f.cat.Captions(ctx, id), 2)

	f.cat.Invalidate(id)
	_, err = f.cat.Text(ctx, id, "job", blob.Keys.Master(vid))
	require.Error(t, err, "invalidated")
}

func TestCacheIsBounded(t *testing.T) {
	c := newTTLCache[int, int](time.Minute, 2, time.Now)
	c.set(1, 1)
	c.set(2, 2)
	c.set(3, 3)
	_, ok := c.get(1)
	assert.False(t, ok)
	v, ok := c.get(3)
	assert.True(t, ok)
	assert.Equal(t, 3, v)
}
