package api_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/users/api"
	"github.com/franco-grobler/streamy-backend/internal/users/models"
	"github.com/franco-grobler/streamy-backend/internal/users/userstest"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
)

// servedHarness is a harness whose store is reachable over HTTP, so a test
// can PUT to the URLs the handler issues, as a client would.
func servedHarness(t *testing.T, opts ...api.Option) *harness {
	t.Helper()

	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	images, err := blob.NewLocal(t.TempDir(), srv.URL+"/blob", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = images.Close() })
	handler = http.StripPrefix("/blob", images.Handler())

	h := &harness{accounts: &fakeAccounts{}, store: newFakeStore(), images: images}
	h.server = api.NewServer(
		api.NewService(h.accounts, h.store, h.store, images, userstest.Authenticator{},
			models.Preferences{}, opts...),
		userstest.Authenticator{},
	)

	return h
}

// upload PUTs data to an issued upload, with the headers it names.
func upload(t *testing.T, issued map[string]any, data []byte) int {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), issued["method"].(string),
		issued["url"].(string), bytes.NewReader(data))
	require.NoError(t, err)
	for k, v := range issued["headers"].(map[string]any) {
		req.Header.Set(k, v.(string))
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()

	return res.StatusCode
}

// The whole flow: ask for URLs, PUT the images straight to the store,
// confirm, and see them on the channel.
func TestBrandingUploadRoundTrip(t *testing.T) {
	h := servedHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	base := "/channels/" + c.ID.String() + "/branding"

	keys := map[string]any{}
	for kind, contentType := range map[string]string{"avatar": "image/png", "banner": "image/jpeg"} {
		before := time.Now()
		code, issued := h.do(t, http.MethodPost, base+"/uploads", map[string]any{
			"kind": kind, "contentType": contentType, "sizeBytes": 3,
		}, &owner)
		require.Equal(t, http.StatusCreated, code, issued)

		assert.Equal(t, blob.Keys.ChannelImage(c.ID.String(), kind), issued["key"])
		assert.Equal(t, "PUT", issued["method"])
		assert.Equal(t, map[string]any{"Content-Type": contentType}, issued["headers"])
		expires, err := time.Parse(time.RFC3339, issued["expiresAt"].(string))
		require.NoError(t, err)
		assert.WithinDuration(t, before.Add(api.DefaultUploadTTL), expires, 5*time.Second)

		// The signed type is the only one the store accepts.
		wrong := map[string]any{
			"url": issued["url"], "method": "PUT",
			"headers": map[string]any{"Content-Type": "text/html"},
		}
		assert.Equal(t, http.StatusForbidden, upload(t, wrong, []byte("<p>")))
		require.Equal(t, http.StatusOK, upload(t, issued, []byte("img")))

		keys[kind+"Key"] = issued["key"]
	}

	code, body := h.do(t, http.MethodPut, base, keys, &owner)
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body["avatarUrl"], blob.Keys.ChannelImage(c.ID.String(), "avatar"))
	assert.Contains(t, body["bannerUrl"], blob.Keys.ChannelImage(c.ID.String(), "banner"))

	obj, err := h.images.Stat(t.Context(), blob.Keys.ChannelImage(c.ID.String(), "avatar"))
	require.NoError(t, err)
	assert.Equal(t, "image/png", obj.ContentType, "the key says .jpg; the object says what it is")
}

func TestCreateBrandingUploadRequests(t *testing.T) {
	h := servedHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	path := "/channels/" + c.ID.String() + "/branding/uploads"
	valid := map[string]any{"kind": "avatar", "contentType": "image/jpeg", "sizeBytes": 1024}

	with := func(k string, v any) map[string]any {
		out := map[string]any{}
		for key, val := range valid {
			out[key] = val
		}
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
		return out
	}

	cases := map[string]struct {
		body   map[string]any
		caller *uuid.UUID
		path   string
		want   int
		slug   string
	}{
		"owner": {body: valid, caller: &owner, want: http.StatusCreated},
		"largest avatar": {
			body:   with("sizeBytes", api.MaxAvatarBytes),
			caller: &owner,
			want:   http.StatusCreated,
		},
		"avatar over its limit": {
			body:   with("sizeBytes", api.MaxAvatarBytes+1),
			caller: &owner,
			want:   http.StatusUnprocessableEntity,
			slug:   "too_large",
		},
		"banner over avatar's": {
			body: map[string]any{
				"kind":        "banner",
				"contentType": "image/webp",
				"sizeBytes":   api.MaxAvatarBytes + 1,
			},
			caller: &owner,
			want:   http.StatusCreated,
		},
		"banner over its limit": {
			body: map[string]any{
				"kind":        "banner",
				"contentType": "image/webp",
				"sizeBytes":   api.MaxBannerBytes + 1,
			},
			caller: &owner,
			want:   http.StatusUnprocessableEntity,
		},
		"empty file": {
			body:   with("sizeBytes", 0),
			caller: &owner,
			want:   http.StatusUnprocessableEntity,
		},
		"unknown kind": {
			body:   with("kind", "logo"),
			caller: &owner,
			want:   http.StatusUnprocessableEntity,
		},
		"not an image": {
			body:   with("contentType", "text/html"),
			caller: &owner,
			want:   http.StatusUnprocessableEntity,
		},
		"no content type": {
			body:   with("contentType", nil),
			caller: &owner,
			want:   http.StatusUnprocessableEntity,
		},
		"anonymous": {body: valid, want: http.StatusUnauthorized},
		"stranger": {
			body:   valid,
			caller: ptr(uuid.NewV7()),
			want:   http.StatusForbidden,
		},
		"unknown channel": {
			body:   valid,
			caller: &owner,
			path:   "/channels/" + uuid.NewV7().String() + "/branding/uploads",
			want:   http.StatusNotFound,
		},
		"channel is not an uuid": {
			body:   valid,
			caller: &owner,
			path:   "/channels/nope/branding/uploads",
			want:   http.StatusUnprocessableEntity,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := path
			if tc.path != "" {
				p = tc.path
			}
			code, body := h.do(t, http.MethodPost, p, tc.body, tc.caller)
			assert.Equal(t, tc.want, code, body)
			if tc.slug != "" {
				assert.Contains(t, mustJSON(t, body), tc.slug)
			}
		})
	}
}

func TestBrandingUploadTTLIsConfigurable(t *testing.T) {
	for name, tc := range map[string]struct {
		ttl, want time.Duration
	}{
		"configured": {ttl: 2 * time.Minute, want: 2 * time.Minute},
		"unset":      {ttl: 0, want: api.DefaultUploadTTL},
	} {
		t.Run(name, func(t *testing.T) {
			h := servedHarness(t, api.WithUploadTTL(tc.ttl))
			owner := h.withProfile(nil)
			c := h.withChannel(owner)

			before := time.Now()
			code, issued := h.do(
				t,
				http.MethodPost,
				"/channels/"+c.ID.String()+"/branding/uploads",
				map[string]any{
					"kind":        "banner",
					"contentType": "image/png",
					"sizeBytes":   1,
				},
				&owner,
			)
			require.Equal(t, http.StatusCreated, code, issued)

			expires, err := time.Parse(time.RFC3339, issued["expiresAt"].(string))
			require.NoError(t, err)
			assert.WithinDuration(t, before.Add(tc.want), expires, 5*time.Second)
		})
	}
}

// What landed at the key is checked on confirmation, because neither the
// size nor, on every store, the type could be enforced on the upload; an
// object that fails is deleted.
func TestReplaceBrandingRejectsWhatLanded(t *testing.T) {
	cases := map[string]struct {
		avatarType string
		avatarSize int64
		slug       string
	}{
		"not an image": {avatarType: "text/html", avatarSize: 4, slug: "wrong_type"},
		"avatar too large": {
			avatarType: "image/jpeg",
			avatarSize: api.MaxAvatarBytes + 1,
			slug:       "too_large",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			owner := h.withProfile(nil)
			c := h.withChannel(owner)
			avatar := blob.Keys.ChannelImage(c.ID.String(), "avatar")
			banner := blob.Keys.ChannelImage(c.ID.String(), "banner")

			_, err := h.images.Put(
				t.Context(),
				avatar,
				bytes.NewReader(make([]byte, tc.avatarSize)),
				blob.PutOptions{ContentType: tc.avatarType},
			)
			require.NoError(t, err)
			// A banner over the avatar's limit is within its own.
			_, err = h.images.Put(
				t.Context(),
				banner,
				bytes.NewReader(make([]byte, api.MaxAvatarBytes+1)),
				blob.PutOptions{ContentType: "image/webp"},
			)
			require.NoError(t, err)

			code, body := h.do(t, http.MethodPut, "/channels/"+c.ID.String()+"/branding",
				map[string]any{"avatarKey": avatar, "bannerKey": banner}, &owner)
			require.Equal(t, http.StatusUnprocessableEntity, code, body)
			assert.Contains(t, mustJSON(t, body), tc.slug)
			assert.NotContains(t, mustJSON(t, body), "bannerKey", "the banner is acceptable")

			_, err = h.images.Stat(t.Context(), avatar)
			require.ErrorIs(t, err, blob.ErrNotFound, "the rejected avatar is deleted")
			_, err = h.images.Stat(t.Context(), banner)
			require.NoError(t, err, "the acceptable banner is kept")
			assert.Nil(t, h.store.channels[c.ID].Avatar, "nothing recorded")
		})
	}
}

// brokenImages fails the calls named, and passes the rest to the store.
type brokenImages struct {
	*blob.Local
	presign, delete error
}

func (b brokenImages) PresignPut(
	ctx context.Context,
	key, ct string,
	ttl time.Duration,
) (string, error) {
	if b.presign != nil {
		return "", b.presign
	}
	return b.Local.PresignPut(ctx, key, ct, ttl)
}

func (b brokenImages) Delete(ctx context.Context, key string) error {
	if b.delete != nil {
		return b.delete
	}
	return b.Local.Delete(ctx, key)
}

func TestBrandingUploadStorageFailures(t *testing.T) {
	h := newHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)

	h.server = h.serve(brokenImages{Local: h.images, presign: errors.New("store down")})
	code, _ := h.do(t, http.MethodPost, "/channels/"+c.ID.String()+"/branding/uploads",
		map[string]any{"kind": "avatar", "contentType": "image/jpeg", "sizeBytes": 1}, &owner)
	assert.Equal(t, http.StatusInternalServerError, code)

	// A rejected image that cannot be deleted is still rejected; the reaper
	// collects the orphan.
	h.server = h.serve(brokenImages{Local: h.images, delete: errors.New("store down")})
	for _, kind := range []string{"avatar", "banner"} {
		_, err := h.images.Put(t.Context(), blob.Keys.ChannelImage(c.ID.String(), kind),
			strings.NewReader("<p>"), blob.PutOptions{ContentType: "text/html"})
		require.NoError(t, err)
	}
	code, body := h.do(t, http.MethodPut, "/channels/"+c.ID.String()+"/branding", map[string]any{
		"avatarKey": blob.Keys.ChannelImage(c.ID.String(), "avatar"),
		"bannerKey": blob.Keys.ChannelImage(c.ID.String(), "banner"),
	}, &owner)
	assert.Equal(t, http.StatusUnprocessableEntity, code, body)
	assert.Contains(t, mustJSON(t, body), "wrong_type")
}

func TestCreateBrandingUploadRequiresACaller(t *testing.T) {
	h := newHarness(t)
	s := api.NewService(h.accounts, h.store, h.store, h.images, userstest.Authenticator{},
		models.Preferences{})

	_, err := s.CreateBrandingUpload(t.Context(), api.CreateBrandingUploadRequest{})
	require.Error(t, err)
}
