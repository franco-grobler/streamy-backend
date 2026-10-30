package services_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
	"github.com/franco-grobler/streamy-backend/internal/video/videotest"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

func bytesReader(s string) io.Reader { return strings.NewReader(s) }

// The whole resumable flow, with bytes going only to the store: open a
// session, PUT each part to its pre-signed URL, resume, complete.
func TestUploadEndToEnd(t *testing.T) {
	e := videotest.New(t)
	ctx := t.Context()
	data := []byte("the quick brown fox")
	_, v, up := e.Draft(t, int64(len(data)))
	require.Equal(t, 5, up.PartCount)

	// Send the first two parts, then "reconnect" and ask what landed.
	first := *up
	first.Presigned = up.Presigned[:2]
	e.PutParts(t, &first, data)

	resumed, err := e.Service.GetUpload(ctx, up.ID)
	require.NoError(t, err)
	assert.Equal(t, models.UploadOpen, resumed.Status)
	require.Len(t, resumed.Received, 2)
	assert.Equal(t, 1, resumed.Received[0].Number)
	require.Len(t, resumed.Presigned, 3, "URLs only for the parts still missing")
	assert.Equal(t, 3, resumed.Presigned[0].Number)

	// Fresh URLs for the rest, as a client whose URLs expired would ask.
	fresh, err := e.Service.PresignParts(ctx, up.ID, []int{5, 3, 4, 3})
	require.NoError(t, err)
	require.Len(t, fresh, 3, "duplicates collapse")
	rest := *up
	rest.Presigned = fresh
	e.PutParts(t, &rest, data)

	after, err := e.Service.GetUpload(ctx, up.ID)
	require.NoError(t, err)
	require.Len(t, after.Received, 5)
	assert.Empty(t, after.Presigned)

	// Complete with the ETags the store returned, quoted as S3 quotes them.
	parts := make([]models.Part, 0, 5)
	for _, p := range after.Received {
		parts = append(parts, models.Part{Number: p.Number, ETag: `"` + p.ETag + `"`})
	}
	done, completed, err := e.Service.CompleteUpload(ctx, up.ID, parts)
	require.NoError(t, err)

	assert.Equal(t, models.StatusUploaded, done.Status)
	assert.Equal(t, blob.Keys.Source(v.ID.String()), done.SourceKey)
	assert.Equal(t, models.UploadCompleted, completed.Status)
	assert.Len(t, completed.Parts, 5)
	require.NotNil(t, completed.CompletedAt)

	// The object is the bytes, in order.
	r, obj, err := e.Store.Get(ctx, done.SourceKey)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	_ = r.Close()
	require.NoError(t, err)
	assert.Equal(t, data, got)
	assert.Equal(t, int64(len(data)), obj.Size)

	events := e.Events(t, videocontract.SubjectUploadCompleted)
	require.Len(t, events, 1, "upload.completed is in the outbox with the state change")
	var payload videocontract.VideoUploadCompleted
	videotest.Decode(t, events[0], &payload)
	assert.Equal(t, v.ID.String(), payload.GetVideoId())
	assert.Equal(t, v.ChannelID.String(), payload.GetChannelId())
	assert.Equal(t, done.SourceKey, payload.GetSourceObjectKey())

	// A completed session reports its manifest and no URLs.
	closed, err := e.Service.GetUpload(ctx, up.ID)
	require.NoError(t, err)
	assert.Equal(t, models.UploadCompleted, closed.Status)
	assert.Len(t, closed.Received, 5)
	assert.Empty(t, closed.Presigned)

	_, _, err = e.Service.CompleteUpload(ctx, up.ID, parts)
	var conflict *models.ConflictError
	assert.ErrorAs(t, err, &conflict, "a session completes once")
	_, err = e.Service.PresignParts(ctx, up.ID, []int{1})
	assert.ErrorAs(t, err, &conflict)
}

func TestCompleteUploadRejectsABadManifest(t *testing.T) {
	e := videotest.New(t)
	data := []byte("012345678")
	_, _, up := e.Draft(t, int64(len(data)))
	partial := *up
	partial.Presigned = up.Presigned[:2]
	landed := e.PutParts(t, &partial, data)

	cases := map[string][]models.Part{
		"out of range":   {{Number: 1, ETag: "x"}, {Number: 2, ETag: "x"}, {Number: 4, ETag: "x"}},
		"listed twice":   {{Number: 1, ETag: "x"}, {Number: 1, ETag: "x"}, {Number: 2, ETag: "x"}},
		"too few":        {landed[0], landed[1]},
		"not uploaded":   {landed[0], landed[1], {Number: 3, ETag: "x"}},
		"wrong checksum": {landed[0], {Number: 2, ETag: "deadbeef"}, {Number: 3, ETag: "x"}},
	}
	for name, parts := range cases {
		_, _, err := e.Service.CompleteUpload(t.Context(), up.ID, parts)
		var invalid *models.InvalidError
		require.ErrorAs(t, err, &invalid, name)
		assert.Equal(t, "parts", invalid.Field, name)
	}

	got, err := e.Service.GetVideo(t.Context(), up.VideoID)
	require.NoError(t, err)
	assert.Equal(t, models.StatusUploading, got.Status, "nothing moved")
	assert.Empty(t, e.Events(t, videocontract.SubjectUploadCompleted))
}

// A retry after the object was assembled but before the row committed
// finds the multipart upload gone and the object present, and finishes.
func TestCompleteUploadRecoversAfterTheObjectWasAssembled(t *testing.T) {
	e := videotest.New(t)
	data := []byte("01234567")
	_, _, up := e.Draft(t, int64(len(data)))
	parts := e.PutParts(t, up, data)

	blobParts := make([]blob.Part, 0, len(parts))
	for _, p := range parts {
		blobParts = append(blobParts, blob.Part{Number: p.Number, ETag: strings.Trim(p.ETag, `"`)})
	}
	_, err := e.Store.CompleteMultipart(
		t.Context(),
		up.ObjectKey,
		blob.UploadID(up.MultipartID),
		blobParts,
	)
	require.NoError(t, err)

	v, _, err := e.Service.CompleteUpload(t.Context(), up.ID, parts)
	require.NoError(t, err)
	assert.Equal(t, models.StatusUploaded, v.Status)
}

func TestCompleteUploadWithTheStoreGone(t *testing.T) {
	e := videotest.New(t)
	_, _, up := e.Draft(t, 4)
	require.NoError(
		t,
		e.Store.AbortMultipart(t.Context(), up.ObjectKey, blob.UploadID(up.MultipartID)),
	)

	_, _, err := e.Service.CompleteUpload(t.Context(), up.ID, []models.Part{{Number: 1, ETag: "x"}})
	assert.Error(t, err, "neither the upload nor the object exists")
	_, err = e.Service.GetUpload(t.Context(), up.ID)
	assert.Error(t, err)
}

func TestPresignPartsValidatesNumbers(t *testing.T) {
	e := videotest.New(t)
	_, _, up := e.Draft(t, 8)

	_, err := e.Service.PresignParts(t.Context(), up.ID, []int{1, 3})
	var invalid *models.InvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "partNumbers", invalid.Field)

	_, err = e.Service.PresignParts(t.Context(), uuid.NewV7(), []int{1})
	assert.ErrorIs(t, err, models.ErrNotFound)
}

func TestAbortUploadReturnsTheVideoToDraft(t *testing.T) {
	e := videotest.New(t)
	owner, v, up := e.Draft(t, 8)
	e.PutParts(t, up, []byte("01234567"))

	require.NoError(t, e.Service.AbortUpload(t.Context(), up.ID))

	got, err := e.Service.GetVideo(t.Context(), v.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatusDraft, got.Status)

	session, err := e.Service.FindUpload(t.Context(), up.ID)
	require.NoError(t, err)
	assert.Equal(t, models.UploadAborted, session.Status)

	_, err = e.Store.ListParts(t.Context(), up.ObjectKey, blob.UploadID(up.MultipartID))
	assert.Error(t, err, "the multipart upload was aborted")
	assert.Zero(t, e.Count(t, `select count(*) from video.object_deletions`))

	require.NoError(t, e.Service.AbortUpload(t.Context(), up.ID), "aborting twice is fine")
	assert.ErrorIs(t, e.Service.AbortUpload(t.Context(), uuid.NewV7()), models.ErrNotFound)

	// The draft takes a new session.
	again, err := e.Service.CreateUpload(t.Context(), owner, models.NewUpload{
		VideoID: v.ID, SizeBytes: 12, PartCount: 1,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, again.PartCount)
	assert.Len(t, again.Presigned, 1, "only as many URLs as asked for")
}

func TestAbortCompletedUploadConflicts(t *testing.T) {
	e := videotest.New(t)
	_, v := e.Uploaded(t)

	var upID uuid.UUID
	require.NoError(t, e.DB.QueryRow(`select id from video.uploads where video_id = $1`,
		v.ID.String()).Scan(pg.UUID(&upID)))

	err := e.Service.AbortUpload(t.Context(), upID)
	var conflict *models.ConflictError
	assert.ErrorAs(t, err, &conflict)
}

func TestCreateUploadFailures(t *testing.T) {
	e := videotest.New(t)
	owner, v, _ := e.Draft(t, 4)

	_, err := e.Service.CreateUpload(
		t.Context(),
		owner,
		models.NewUpload{VideoID: v.ID, SizeBytes: 4},
	)
	var conflict *models.ConflictError
	assert.ErrorAs(t, err, &conflict, "only a draft takes a session")

	_, err = e.Service.CreateUpload(
		t.Context(),
		uuid.NewV7(),
		models.NewUpload{VideoID: v.ID, SizeBytes: 4},
	)
	assert.ErrorIs(t, err, models.ErrForbidden)

	_, err = e.Service.CreateUpload(
		t.Context(),
		owner,
		models.NewUpload{VideoID: uuid.NewV7(), SizeBytes: 4},
	)
	assert.ErrorIs(t, err, models.ErrNotFound)
}

// Two sessions racing for one draft: the second finds it no longer a draft
// and its multipart upload is aborted.
func TestCreateUploadRace(t *testing.T) {
	e := videotest.New(t)
	owner, v, up := e.Draft(t, 4)
	require.NoError(t, e.Service.AbortUpload(t.Context(), up.ID))

	_, err := e.Service.CreateUpload(
		t.Context(),
		owner,
		models.NewUpload{VideoID: v.ID, SizeBytes: 4},
	)
	require.NoError(t, err)

	// Force the stale read the lock guards against.
	_, err = e.DB.Exec(`update video.videos set status = 'draft' where id = $1`, v.ID.String())
	require.NoError(t, err)
	_, err = e.Service.CreateUpload(
		t.Context(),
		owner,
		models.NewUpload{VideoID: v.ID, SizeBytes: 4},
	)
	var conflict *models.ConflictError
	assert.ErrorAs(t, err, &conflict, "the unique open-session index refuses a second session")
	assert.Equal(t, 1, e.Count(t, `select count(*) from video.uploads where status = 'open'`))
}

func TestExpiredSessions(t *testing.T) {
	e := videotest.New(t)
	_, v, up := e.Draft(t, 8)
	e.PutParts(t, up, []byte("01234567"))
	_, _, fresh := e.Draft(t, 4)

	n, err := e.Service.SweepAbandoned(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n, "nothing has expired yet")

	e.Clock.Advance(e.Config.Upload.SessionTTL)

	session, err := e.Service.FindUpload(t.Context(), up.ID)
	require.NoError(t, err)
	assert.Equal(t, models.UploadExpired, session.Status, "reported expired before the sweep runs")
	_, err = e.Service.PresignParts(t.Context(), up.ID, []int{1})
	var conflict *models.ConflictError
	assert.ErrorAs(t, err, &conflict)
	_, _, err = e.Service.CompleteUpload(t.Context(), up.ID, nil)
	assert.ErrorAs(t, err, &conflict)

	n, err = e.Service.SweepAbandoned(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	got, err := e.Service.GetVideo(t.Context(), v.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatusDraft, got.Status)
	_, err = e.Store.ListParts(t.Context(), up.ObjectKey, blob.UploadID(up.MultipartID))
	assert.Error(t, err, "the sweep aborted the multipart upload")
	assert.Equal(t, 2, e.Count(t, `select count(*) from video.uploads where status = 'expired'`))
	_ = fresh

	n, err = e.Service.SweepAbandoned(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
}

// The sweep runs on every instance; rows locked by one are skipped by the
// others rather than waited on or processed twice.
func TestSweepsSkipLockedRows(t *testing.T) {
	e := videotest.New(t)
	_, _, up := e.Draft(t, 4)
	e.Clock.Advance(e.Config.Upload.SessionTTL)

	tx, err := e.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.Exec(`select id from video.uploads where id = $1 for update`, up.ID.String())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	n, err := e.Service.SweepAbandoned(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "the locked row is another instance's")
	require.NoError(t, tx.Rollback())

	n, err = e.Service.SweepAbandoned(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// Parts that the store refuses surface as an error from the client's PUT,
// not from the module, which never sees the bytes.
func TestPresignedURLsAreScopedToTheirPart(t *testing.T) {
	e := videotest.New(t)
	_, _, up := e.Draft(t, 8)

	tampered := strings.Replace(up.Presigned[0].URL, "partNumber=1", "partNumber=2", 1)
	req, err := http.NewRequest(http.MethodPut, tampered, bytes.NewReader([]byte("0123")))
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusForbidden, res.StatusCode)
}
