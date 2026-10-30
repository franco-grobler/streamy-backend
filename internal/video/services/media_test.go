package services_test

import (
	"net/url"
	"path"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/services"
	"github.com/franco-grobler/streamy-backend/internal/video/videotest"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// put stores a small file at key with the type its extension implies, as
// the URL a creator is issued for it would require.
func put(t *testing.T, e *videotest.Env, key string) {
	t.Helper()
	_, err := e.Store.Put(t.Context(), key, bytesReader("data"),
		blob.PutOptions{ContentType: typeFor(key)})
	require.NoError(t, err)
}

func typeFor(key string) string {
	switch path.Ext(key) {
	case ".vtt":
		return services.CaptionContentType
	case ".jpg":
		return services.ThumbnailContentType
	}
	return "application/octet-stream"
}

func updatedFields(t *testing.T, e *videotest.Env) []videocontract.VideoField {
	t.Helper()
	var out []videocontract.VideoField
	for _, ev := range e.Events(t, videocontract.SubjectUpdated) {
		var p videocontract.VideoUpdated
		videotest.Decode(t, ev, &p)
		out = append(out, p.GetChangedFields()...)
	}
	return out
}

func TestCaptionLifecycle(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Published(t)
	ctx := t.Context()
	key := blob.Keys.Caption(v.ID.String(), "en-us")
	put(t, e, key)

	created, err := e.Service.CreateCaption(
		ctx,
		v.ID,
		models.Caption{Language: "en-US", Label: "English", ObjectKey: key},
	)
	require.NoError(t, err)
	assert.Equal(t, "en-us", created.Language, "tags compare case-insensitively")
	assert.Equal(t, "English", created.Label)
	assert.False(t, created.Automatic)

	signed, err := url.Parse(created.URL)
	require.NoError(t, err)
	assert.Equal(t, "GET", signed.Query().Get("op"), "served by a pre-signed URL")

	_, err = e.Service.CreateCaption(ctx, v.ID, models.Caption{Language: "en-us", ObjectKey: key})
	var conflict *models.ConflictError
	assert.ErrorAs(t, err, &conflict, "one track per language")

	replaced, err := e.Service.ReplaceCaption(
		ctx,
		v.ID,
		models.Caption{Language: "EN-us", Label: "US", ObjectKey: key},
	)
	require.NoError(t, err)
	assert.Equal(t, "US", replaced.Label)

	list, err := e.Service.ListCaptions(ctx, v.ID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.NotEmpty(t, list[0].URL)

	require.NoError(t, e.Service.DeleteCaption(ctx, v.ID, "en-US"))
	_, err = e.Store.Stat(ctx, key)
	assert.ErrorIs(t, err, blob.ErrNotFound, "the file goes after the row")
	assert.ErrorIs(t, e.Service.DeleteCaption(ctx, v.ID, "en-us"), models.ErrNotFound)
	assert.ErrorIs(t, e.Service.DeleteCaption(ctx, v.ID, "!!"), models.ErrNotFound)

	assert.Equal(t, []videocontract.VideoField{
		videocontract.VideoField_VIDEO_FIELD_CAPTIONS,
		videocontract.VideoField_VIDEO_FIELD_CAPTIONS,
		videocontract.VideoField_VIDEO_FIELD_CAPTIONS,
	}, updatedFields(t, e))
}

func TestCaptionValidation(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Published(t)
	ctx := t.Context()
	key := blob.Keys.Caption(v.ID.String(), "fr")

	cases := map[string]models.Caption{
		"bad language": {Language: "fr_FR", ObjectKey: key},
		"other key":    {Language: "fr", ObjectKey: "captions/elsewhere.vtt"},
		"not uploaded": {Language: "fr", ObjectKey: key},
		"another video": {
			Language:  "fr",
			ObjectKey: blob.Keys.Caption(uuid.NewV7().String(), "fr"),
		},
	}
	for name, c := range cases {
		_, err := e.Service.CreateCaption(ctx, v.ID, c)
		var invalid *models.InvalidError
		require.ErrorAs(t, err, &invalid, name)
		_, err = e.Service.ReplaceCaption(ctx, v.ID, c)
		require.ErrorAs(t, err, &invalid, name)
	}

	put(t, e, key)
	_, err := e.Service.ReplaceCaption(ctx, v.ID, models.Caption{Language: "fr", ObjectKey: key})
	assert.ErrorIs(t, err, models.ErrNotFound, "no track to replace")

	other := uuid.NewV7()
	otherKey := blob.Keys.Caption(other.String(), "fr")
	put(t, e, otherKey)
	_, err = e.Service.CreateCaption(
		ctx,
		other,
		models.Caption{Language: "fr", ObjectKey: otherKey},
	)
	assert.ErrorIs(t, err, models.ErrNotFound, "no such video")

	lang, err := services.NormaliseLanguage("zh-Hant-TW")
	require.NoError(t, err)
	assert.Equal(t, "zh-hant-tw", lang)
}

func thumbKey(v *models.Video, name string) string {
	return blob.Keys.Thumbnail(v.ID.String(), name)
}

func TestThumbnails(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)
	ctx := t.Context()

	put(t, e, thumbKey(v, "1"))
	put(t, e, thumbKey(v, "0"))
	put(t, e, thumbKey(v, "custom-old"))
	put(t, e, "images/videos/"+v.ID.String()+"/thumbnails/notes.txt")

	thumbs, err := e.Service.ListThumbnails(ctx, v.ID)
	require.NoError(t, err)
	require.Len(t, thumbs, 2, "generated .jpg files only; uploaded ones are recorded when selected")
	assert.Equal(t, thumbKey(v, "0"), thumbs[0].ObjectKey)
	assert.True(t, thumbs[0].Selected, "the first generated thumbnail is selected by default")
	assert.Equal(t, e.Store.PublicURL(thumbKey(v, "0")), thumbs[0].URL, "served unsigned")
	assert.Equal(t, models.ThumbnailGenerated, thumbs[0].Kind)
	assert.Equal(t, thumbKey(v, "0"), get(t, e, v.ID).ThumbnailKey)

	custom := thumbKey(v, "custom-new")
	put(t, e, custom)
	selected, err := e.Service.SetThumbnail(ctx, v.ID, custom)
	require.NoError(t, err)
	assert.Equal(t, models.ThumbnailUploaded, selected.Kind)
	assert.True(t, selected.Selected)
	assert.Equal(t, custom, get(t, e, v.ID).ThumbnailKey)

	// Selecting a generated one by key works as well.
	again, err := e.Service.SetThumbnail(ctx, v.ID, thumbKey(v, "1"))
	require.NoError(t, err)
	assert.Equal(t, models.ThumbnailGenerated, again.Kind)

	reset, err := e.Service.ResetThumbnail(ctx, v.ID)
	require.NoError(t, err)
	assert.Equal(t, thumbKey(v, "0"), reset.ObjectKey, "reverted to the first generated one")

	thumbs, err = e.Service.ListThumbnails(ctx, v.ID)
	require.NoError(t, err)
	assert.Len(t, thumbs, 3)
	selectedCount := 0
	for _, th := range thumbs {
		if th.Selected {
			selectedCount++
		}
	}
	assert.Equal(t, 1, selectedCount)
	assert.Len(t, updatedFields(t, e), 3)

	// Deleting the video removes the uploaded image, not transcode's.
	require.NoError(t, e.Service.DeleteVideo(ctx, v.ID))
	_, err = e.Store.Stat(ctx, custom)
	assert.ErrorIs(t, err, blob.ErrNotFound)
	_, err = e.Store.Stat(ctx, thumbKey(v, "0"))
	assert.NoError(t, err, "generated thumbnails are transcode's to remove")
}

func TestThumbnailFailures(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)
	ctx := t.Context()

	_, err := e.Service.ResetThumbnail(ctx, v.ID)
	assert.ErrorIs(t, err, models.ErrNotFound, "nothing generated to revert to")

	thumbs, err := e.Service.ListThumbnails(ctx, v.ID)
	require.NoError(t, err)
	assert.Empty(t, thumbs)

	for _, key := range []string{
		"images/elsewhere.jpg",
		thumbKey(v, "custom-x")[:len(thumbKey(v, "custom-x"))-4] + ".png",
		"images/videos/" + v.ID.String() + "/thumbnails/a/b.jpg",
		"images/videos/" + v.ID.String() + "/thumbnails/.jpg",
		thumbKey(v, "custom-missing"),
	} {
		_, err := e.Service.SetThumbnail(ctx, v.ID, key)
		var invalid *models.InvalidError
		assert.ErrorAs(t, err, &invalid, key)
	}

	other := uuid.NewV7()
	key := blob.Keys.Thumbnail(other.String(), "custom-x")
	put(t, e, key)
	_, err = e.Service.SetThumbnail(ctx, other, key)
	assert.ErrorIs(t, err, models.ErrNotFound)
	_, err = e.Service.ResetThumbnail(ctx, other)
	assert.ErrorIs(t, err, models.ErrNotFound)
}
