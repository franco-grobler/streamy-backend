package blob_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/blob"
)

// S3 runs only when an S3-compatible store is configured, so the default
// `go test ./...` needs no store. `just test-s3` runs them against a
// throwaway Garage (deploy/garage/dev.sh), as CI does.
const s3EndpointEnv = "STREAMY_TEST_S3_ENDPOINT"

// stores returns every backend the conformance tests run against.
func stores(t *testing.T) map[string]blob.Store {
	t.Helper()

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	local, err := blob.NewLocal(t.TempDir(), srv.URL+"/blob", []byte("test-secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	mux.Handle("/blob/", http.StripPrefix("/blob", local.Handler()))

	all := map[string]blob.Store{"local": local}

	if endpoint := os.Getenv(s3EndpointEnv); endpoint != "" {
		bucket := "test-" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")[:16]
		s3, err := blob.NewS3(blob.S3Config{
			Endpoint:     endpoint,
			AccessKey:    os.Getenv("STREAMY_TEST_S3_ACCESS_KEY"),
			SecretKey:    os.Getenv("STREAMY_TEST_S3_SECRET_KEY"),
			Bucket:       bucket,
			PublicBucket: bucket + "-public",
		})
		require.NoError(t, err)
		require.NoError(t, s3.EnsureBucket(t.Context()))
		require.NoError(t, s3.EnsureBucket(t.Context()), "ensuring twice is harmless")
		all["s3"] = s3
	}

	return all
}

func forEachStore(t *testing.T, fn func(t *testing.T, s blob.Store)) {
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) { fn(t, s) })
	}
}

func key(prefix string) string {
	return prefix + "/" + uuid.NewV7().String() + "/original"
}

func readAll(t *testing.T, r io.ReadCloser) string {
	t.Helper()
	defer func() { _ = r.Close() }()

	data, err := io.ReadAll(r)
	require.NoError(t, err)

	return string(data)
}

func TestPutGetStatDelete(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		k := key("source")

		obj, err := s.Put(ctx, k, strings.NewReader("hello world"), blob.PutOptions{
			ContentType: "text/plain",
			Size:        11,
			Metadata:    map[string]string{"Origin": "test"},
		})
		require.NoError(t, err)
		assert.Equal(t, int64(11), obj.Size)
		assert.NotEmpty(t, obj.ETag)

		r, got, err := s.Get(ctx, k)
		require.NoError(t, err)
		assert.Equal(t, "hello world", readAll(t, r))
		assert.Equal(t, "text/plain", got.ContentType)

		st, err := s.Stat(ctx, k)
		require.NoError(t, err)
		assert.Equal(t, int64(11), st.Size)
		assert.Equal(t, obj.ETag, st.ETag)

		rr, err := s.GetRange(ctx, k, 6, 5)
		require.NoError(t, err)
		assert.Equal(t, "world", readAll(t, rr))

		rr, err = s.GetRange(ctx, k, 6, -1)
		require.NoError(t, err)
		assert.Equal(t, "world", readAll(t, rr))

		require.NoError(t, s.Delete(ctx, k))
		_, err = s.Stat(ctx, k)
		assert.ErrorIs(t, err, blob.ErrNotFound)
		_, _, err = s.Get(ctx, k)
		assert.ErrorIs(t, err, blob.ErrNotFound)
		assert.NoError(t, s.Delete(ctx, k), "deleting a missing object is not an error")
	})
}

func TestList(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		prefix := "renditions/" + uuid.NewV7().String() + "/"

		for _, name := range []string{"720p/b.ts", "720p/a.ts", "master.m3u8"} {
			_, err := s.Put(
				ctx,
				prefix+name,
				strings.NewReader(name),
				blob.PutOptions{Size: int64(len(name))},
			)
			require.NoError(t, err)
		}
		_, err := s.Put(
			ctx,
			"renditions/other/x.ts",
			strings.NewReader("x"),
			blob.PutOptions{Size: 1},
		)
		require.NoError(t, err)

		var keys []string
		for obj, err := range s.List(ctx, prefix) {
			require.NoError(t, err)
			keys = append(keys, strings.TrimPrefix(obj.Key, prefix))
		}
		assert.Equal(t, []string{"720p/a.ts", "720p/b.ts", "master.m3u8"}, keys)

		// Stopping early is honoured.
		n := 0
		for range s.List(ctx, prefix) {
			n++
			break
		}
		assert.Equal(t, 1, n)
	})
}

func TestPresignedGetAndPut(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		k := key("captions")

		putURL, err := s.Presign(ctx, k, blob.OpPut, time.Minute)
		require.NoError(t, err)

		req, err := http.NewRequestWithContext(
			ctx,
			http.MethodPut,
			putURL,
			strings.NewReader("WEBVTT"),
		)
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)

		getURL, err := s.Presign(ctx, k, blob.OpGet, time.Minute)
		require.NoError(t, err)
		res, err = http.Get(getURL) //nolint:noctx // A test.
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, res.StatusCode)
		assert.Equal(t, "WEBVTT", readAll(t, res.Body))

		// A GET URL does not authorise a PUT.
		req, err = http.NewRequestWithContext(ctx, http.MethodPut, getURL, strings.NewReader("x"))
		require.NoError(t, err)
		res, err = http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		assert.Equal(t, http.StatusForbidden, res.StatusCode)
	})
}

func put(t *testing.T, u, contentType, body string) int {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, u, strings.NewReader(body))
	require.NoError(t, err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()

	return res.StatusCode
}

func refused(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusForbidden
}

// PresignPut signs the Content-Type: the store refuses any other, and the
// object it stores carries the signed one.
func TestPresignPutSignsContentType(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		k := key("captions")

		u, err := s.PresignPut(ctx, k, "text/vtt", time.Minute)
		require.NoError(t, err)

		// S3 answers a missing signed header with 400, a mismatched one
		// with 403; either way the PUT is refused.
		assert.True(t, refused(put(t, u, "", "WEBVTT")), "no Content-Type")
		assert.True(t, refused(put(t, u, "text/html", "WEBVTT")), "another Content-Type")
		_, err = s.Stat(ctx, k)
		require.ErrorIs(t, err, blob.ErrNotFound, "a refused PUT stores nothing")

		require.Equal(t, http.StatusOK, put(t, u, "text/vtt", "WEBVTT"))
		obj, err := s.Stat(ctx, k)
		require.NoError(t, err)
		assert.Equal(t, "text/vtt", obj.ContentType)
		assert.Equal(t, int64(6), obj.Size)
	})
}

// Without a type, PresignPut is an ordinary PUT URL.
func TestPresignPutWithoutContentType(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		k := key("captions")

		u, err := s.PresignPut(ctx, k, "", time.Minute)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, put(t, u, "image/png", "png"))

		obj, err := s.Stat(ctx, k)
		require.NoError(t, err)
		assert.Equal(t, "image/png", obj.ContentType)
	})
}

func TestLocalPresignPutRejectsTampering(t *testing.T) {
	s := stores(t)["local"]
	ctx := t.Context()
	k := key("captions")

	u, err := s.PresignPut(ctx, k, "text/vtt", time.Minute)
	require.NoError(t, err)
	assert.Contains(t, u, "contentType=text%2Fvtt")

	other := strings.Replace(u, "contentType=text%2Fvtt", "contentType=text%2Fhtml", 1)
	assert.Equal(t, http.StatusForbidden, put(t, other, "text/html", "<p>"),
		"the signed type cannot be swapped")
	stripped := strings.Replace(u, "contentType=text%2Fvtt&", "", 1)
	assert.Equal(t, http.StatusForbidden, put(t, stripped, "text/html", "<p>"),
		"nor dropped")

	_, err = s.PresignPut(ctx, "../escape", "text/vtt", time.Minute)
	assert.Error(t, err)
}

func TestS3PresignPutSignsContentTypeHeader(t *testing.T) {
	s, err := blob.NewS3(
		blob.S3Config{Endpoint: "localhost:1", AccessKey: "a", SecretKey: "b", Bucket: "streamy"},
	)
	require.NoError(t, err)

	u, err := s.PresignPut(t.Context(), "captions/v/en.vtt", "text/vtt", time.Minute)
	require.NoError(t, err)
	assert.Contains(t, u, "X-Amz-SignedHeaders=content-type%3Bhost")

	_, err = s.PresignPut(t.Context(), "captions/v/en.vtt", "text/vtt", 8*24*time.Hour)
	assert.Error(t, err, "S3 caps a pre-signed URL at seven days")
}

func TestPresignedURLExpires(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		k := key("captions")
		_, err := s.Put(ctx, k, strings.NewReader("x"), blob.PutOptions{Size: 1})
		require.NoError(t, err)

		u, err := s.Presign(ctx, k, blob.OpGet, time.Second)
		require.NoError(t, err)
		time.Sleep(2100 * time.Millisecond)

		res, err := http.Get(u) //nolint:noctx // A test.
		require.NoError(t, err)
		_ = res.Body.Close()
		// Refused either way: S3 answers 403, Garage 400.
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusForbidden}, res.StatusCode)
	})
}

// uploadPart PUTs a part to its pre-signed URL, as a client does, and returns
// the ETag the store reports.
func uploadPart(
	t *testing.T,
	s blob.Store,
	k string,
	id blob.UploadID,
	n int,
	data []byte,
) blob.Part {
	t.Helper()

	u, err := s.PresignPart(t.Context(), k, id, n, time.Minute)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, u, bytes.NewReader(data))
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)

	etag := strings.Trim(res.Header.Get("ETag"), `"`)
	require.NotEmpty(t, etag)

	return blob.Part{Number: n, ETag: etag}
}

func TestMultipartThroughPresignedParts(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		k := key("source")

		id, err := s.CreateMultipart(ctx, k, blob.PutOptions{ContentType: "video/mp4"})
		require.NoError(t, err)

		// S3 requires every part but the last to be at least 5 MiB.
		first := bytes.Repeat([]byte("a"), 5<<20)
		second := []byte("tail")

		// Parts may land out of order, as a parallel client sends them.
		p2 := uploadPart(t, s, k, id, 2, second)
		p1 := uploadPart(t, s, k, id, 1, first)

		landed, err := s.ListParts(ctx, k, id)
		require.NoError(t, err)
		assert.Len(t, landed, 2)

		obj, err := s.CompleteMultipart(ctx, k, id, []blob.Part{p1, p2})
		require.NoError(t, err)
		assert.Equal(t, int64(len(first)+len(second)), obj.Size)

		rr, err := s.GetRange(ctx, k, int64(len(first)), -1)
		require.NoError(t, err)
		assert.Equal(t, "tail", readAll(t, rr))
	})
}

func TestMultipartServerSideAndAbort(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		k := key("source")

		id, err := s.CreateMultipart(ctx, k, blob.PutOptions{})
		require.NoError(t, err)

		p, err := s.PutPart(ctx, k, id, 1, strings.NewReader("only part"))
		require.NoError(t, err)
		assert.Equal(t, 1, p.Number)

		require.NoError(t, s.AbortMultipart(ctx, k, id))

		_, err = s.CompleteMultipart(ctx, k, id, []blob.Part{p})
		assert.Error(t, err, "an aborted upload cannot complete")
		_, err = s.Stat(ctx, k)
		assert.ErrorIs(t, err, blob.ErrNotFound)
	})
}

func TestMultipartRejectsUnknownParts(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		k := key("source")

		id, err := s.CreateMultipart(ctx, k, blob.PutOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.AbortMultipart(context.Background(), k, id) })

		p, err := s.PutPart(ctx, k, id, 1, strings.NewReader("x"))
		require.NoError(t, err)

		_, err = s.CompleteMultipart(ctx, k, id, []blob.Part{p, {Number: 2, ETag: "nope"}})
		assert.Error(t, err)

		_, err = s.CompleteMultipart(ctx, k, id, []blob.Part{{Number: 1, ETag: "wrong"}})
		assert.Error(t, err)
	})
}

func TestPublicURLServesImages(t *testing.T) {
	// Only the local store is checked end to end: public reads on S3 depend
	// on a bucket policy that deployment, not the application, installs.
	s := stores(t)["local"]
	ctx := t.Context()
	k := blob.Keys.Thumbnail(uuid.NewV7().String(), "generated-0")

	_, err := s.Put(ctx, k, strings.NewReader("jpeg"), blob.PutOptions{ContentType: "image/jpeg"})
	require.NoError(t, err)

	res, err := http.Get(s.PublicURL(k)) //nolint:noctx // A test.
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, "image/jpeg", res.Header.Get("Content-Type"))
	assert.Equal(t, "jpeg", readAll(t, res.Body))

	// Outside images/, an unsigned read is refused.
	src := blob.Keys.Source(uuid.NewV7().String())
	_, err = s.Put(ctx, src, strings.NewReader("secret"), blob.PutOptions{})
	require.NoError(t, err)
	res, err = http.Get(s.PublicURL(src)) //nolint:noctx // A test.
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusForbidden, res.StatusCode)
}

func TestLocalRejectsUnsafeKeys(t *testing.T) {
	s := stores(t)["local"]
	ctx := t.Context()

	for _, k := range []string{"", "/abs", "../escape", "a/../../b", ".meta/x", "a//b"} {
		_, err := s.Put(ctx, k, strings.NewReader("x"), blob.PutOptions{})
		assert.Error(t, err, k)
		_, err = s.Stat(ctx, k)
		assert.Error(t, err, k)
		_, err = s.Presign(ctx, k, blob.OpGet, time.Minute)
		assert.Error(t, err, k)
	}
}

func TestLocalHandlerRejectsTampering(t *testing.T) {
	s := stores(t)["local"]
	ctx := t.Context()
	k := key("source")
	_, err := s.Put(ctx, k, strings.NewReader("x"), blob.PutOptions{})
	require.NoError(t, err)

	u, err := s.Presign(ctx, k, blob.OpGet, time.Minute)
	require.NoError(t, err)

	other := strings.Replace(u, k, key("source"), 1)
	res, err := http.Get(other) //nolint:noctx // A test.
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(
		t,
		http.StatusForbidden,
		res.StatusCode,
		"a signature does not transfer to another key",
	)
}

func TestNewLocalNeedsSecret(t *testing.T) {
	_, err := blob.NewLocal(t.TempDir(), "http://x", nil)
	assert.Error(t, err)
}

func TestNewS3NeedsBucket(t *testing.T) {
	_, err := blob.NewS3(blob.S3Config{Endpoint: "localhost:1"})
	assert.Error(t, err)
}

func TestS3PresignUsesPublicEndpoint(t *testing.T) {
	s, err := blob.NewS3(blob.S3Config{
		Endpoint:       "garage.streamy.svc:3900",
		PublicEndpoint: "media.example.test",
		PublicUseSSL:   true,
		AccessKey:      "a",
		SecretKey:      "b",
		Bucket:         "streamy",
	})
	require.NoError(t, err)

	u, err := s.Presign(t.Context(), "source/x/original", blob.OpGet, time.Minute)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(u, "https://media.example.test/streamy/source/x/original?"), u)
	assert.Equal(t, "https://media.example.test/streamy/images/a.jpg", s.PublicURL("images/a.jpg"))
}

func TestS3KeepsPublicKeysInThePublicBucket(t *testing.T) {
	s, err := blob.NewS3(blob.S3Config{
		Endpoint:      "garage.streamy.svc:3900",
		PublicBucket:  "streamy-public",
		PublicBaseURL: "https://images.example.test/",
		AccessKey:     "a",
		SecretKey:     "b",
		Bucket:        "streamy",
	})
	require.NoError(t, err)

	image := blob.Keys.ChannelImage("c", "avatar")
	u, err := s.PresignPut(t.Context(), image, "image/jpeg", time.Minute)
	require.NoError(t, err)
	assert.True(
		t,
		strings.HasPrefix(u, "http://garage.streamy.svc:3900/streamy-public/"+image+"?"),
		u,
	)

	u, err = s.Presign(t.Context(), blob.Keys.Source("v"), blob.OpGet, time.Minute)
	require.NoError(t, err)
	assert.True(
		t,
		strings.HasPrefix(u, "http://garage.streamy.svc:3900/streamy/source/v/original?"),
		u,
	)

	assert.Equal(t, "https://images.example.test/"+image, s.PublicURL(image))
}

func TestListSpansBothBuckets(t *testing.T) {
	forEachStore(t, func(t *testing.T, s blob.Store) {
		ctx := t.Context()
		root := uuid.NewV7().String()
		private, public := "source/"+root+"/original", blob.PublicPrefix+root+"/a.jpg"
		for _, k := range []string{private, public} {
			_, err := s.Put(ctx, k, strings.NewReader("x"), blob.PutOptions{Size: 1})
			require.NoError(t, err)
		}

		keys := func(prefix string) []string {
			var out []string
			for o, err := range s.List(ctx, prefix) {
				require.NoError(t, err)
				if strings.Contains(o.Key, root) {
					out = append(out, o.Key)
				}
			}
			return out
		}
		assert.ElementsMatch(t, []string{private, public}, keys(""))
		assert.Equal(t, []string{public}, keys(blob.PublicPrefix))
		assert.Equal(t, []string{private}, keys("source/"+root))
	})
}

func TestKeys(t *testing.T) {
	assert.Equal(t, "source/v/original", blob.Keys.Source("v"))
	assert.Equal(t, "renditions/v/master.m3u8", blob.Keys.Master("v"))
	assert.Equal(t, "renditions/v/720p/", blob.Keys.RenditionPrefix("v", "720p"))
	assert.Equal(t, "renditions/v/", blob.Keys.Renditions("v"))
	assert.Equal(t, "images/videos/v/thumbnails/0.jpg", blob.Keys.Thumbnail("v", "0"))
	assert.Equal(t, "images/videos/v/storyboard.jpg", blob.Keys.Storyboard("v"))
	assert.Equal(t, "images/channels/c/avatar.jpg", blob.Keys.ChannelImage("c", "avatar"))
	assert.Equal(t, "captions/v/en.vtt", blob.Keys.Caption("v", "en"))
}
