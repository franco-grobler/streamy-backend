package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

// fakeAccounts records the flows it is asked to run.
type fakeAccounts struct {
	registered  []models.Registration
	reconnected []uuid.UUID
	deleted     []uuid.UUID
	err         error
}

func (f *fakeAccounts) Register(
	_ context.Context,
	reg models.Registration,
) (*models.Profile, error) {
	f.registered = append(f.registered, reg)
	if f.err != nil {
		return nil, f.err
	}
	return &models.Profile{
		ID:          uuid.NewV7(),
		DisplayName: reg.DisplayName,
		Country:     reg.Country,
	}, nil
}

func (f *fakeAccounts) Reconnect(
	_ context.Context,
	id uuid.UUID,
	p models.NewProfile,
) (*models.Profile, error) {
	f.reconnected = append(f.reconnected, id)
	if f.err != nil {
		return nil, f.err
	}
	return &models.Profile{ID: id, DisplayName: p.DisplayName}, nil
}

func (f *fakeAccounts) Delete(_ context.Context, id uuid.UUID) error {
	f.deleted = append(f.deleted, id)
	return f.err
}

// fakeStore keeps profiles, preferences and channels in memory.
type fakeStore struct {
	profiles map[uuid.UUID]*models.Profile
	prefs    map[uuid.UUID]*models.Preferences
	channels map[uuid.UUID]*models.Channel

	lastProfileUpdate models.ProfileUpdate
	lastChannelUpdate models.ChannelUpdate
	handleErr         error
	err               error

	// lastBranding is the avatar and banner keys last recorded.
	lastBranding [2]*string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		profiles: map[uuid.UUID]*models.Profile{},
		prefs:    map[uuid.UUID]*models.Preferences{},
		channels: map[uuid.UUID]*models.Channel{},
	}
}

func (f *fakeStore) GetProfile(_ context.Context, id uuid.UUID) (*models.Profile, error) {
	if f.err != nil {
		return nil, f.err
	}
	if p, ok := f.profiles[id]; ok {
		return p, nil
	}
	return nil, models.ErrNotFound
}

// UpdateProfile records the update and applies it, as the store does, so a
// response shows what a client would read back.
func (f *fakeStore) UpdateProfile(
	ctx context.Context,
	id uuid.UUID,
	u models.ProfileUpdate,
) (*models.Profile, error) {
	f.lastProfileUpdate = u
	p, err := f.GetProfile(ctx, id)
	if err != nil {
		return nil, err
	}

	if u.DisplayName != nil {
		p.DisplayName = *u.DisplayName
	}
	p.Description = applyField(p.Description, u.Description)
	p.Country = applyField(p.Country, u.Country)

	return p, nil
}

// applyField is what a models.Field does to the value it changes.
func applyField(current *string, f models.Field[string]) *string {
	switch {
	case !f.Set:
		return current
	case f.Clear:
		return nil
	default:
		v := f.Value
		return &v
	}
}

func (f *fakeStore) GetPreferences(_ context.Context, id uuid.UUID) (*models.Preferences, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.prefs[id], nil
}

func (f *fakeStore) ReplacePreferences(
	_ context.Context,
	id uuid.UUID,
	p models.Preferences,
) (*models.Preferences, error) {
	if _, ok := f.profiles[id]; !ok {
		return nil, models.ErrNotFound
	}
	f.prefs[id] = &p
	return &p, nil
}

func (f *fakeStore) CreateChannel(
	_ context.Context,
	owner uuid.UUID,
	c models.NewChannel,
) (*models.Channel, error) {
	if f.err != nil {
		return nil, f.err
	}
	ch := &models.Channel{
		ID:          uuid.NewV7(),
		OwnerID:     owner,
		Handle:      c.Handle,
		Title:       c.Title,
		Description: c.Description,
	}
	f.channels[ch.ID] = ch
	return ch, nil
}

func (f *fakeStore) GetChannel(_ context.Context, id uuid.UUID) (*models.Channel, error) {
	if f.err != nil {
		return nil, f.err
	}
	if c, ok := f.channels[id]; ok {
		return c, nil
	}
	return nil, models.ErrNotFound
}

func (f *fakeStore) GetChannels(
	context.Context,
	[]uuid.UUID,
) (map[uuid.UUID]*models.Channel, error) {
	return f.channels, nil
}

func (f *fakeStore) GetChannelByHandle(_ context.Context, handle string) (*models.Channel, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, c := range f.channels {
		if strings.EqualFold(c.Handle, handle) {
			return c, nil
		}
	}
	return nil, models.ErrNotFound
}

func (f *fakeStore) GetChannelForUser(_ context.Context, owner uuid.UUID) (*models.Channel, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, c := range f.channels {
		if c.OwnerID == owner {
			return c, nil
		}
	}
	return nil, models.ErrNotFound
}

func (f *fakeStore) UpdateChannel(
	ctx context.Context,
	id uuid.UUID,
	u models.ChannelUpdate,
) (*models.Channel, error) {
	f.lastChannelUpdate = u
	return f.GetChannel(ctx, id)
}

func (f *fakeStore) ReplaceBranding(
	ctx context.Context,
	id uuid.UUID,
	avatar, banner *string,
) (*models.Channel, error) {
	c, err := f.GetChannel(ctx, id)
	if err != nil {
		return nil, err
	}
	f.lastBranding = [2]*string{avatar, banner}
	now := time.UnixMilli(1_700_000_000_000)
	if avatar != nil {
		c.Avatar = &models.Image{Key: *avatar, Version: now}
	}
	if banner != nil {
		c.Banner = &models.Image{Key: *banner, Version: now}
	}
	return c, nil
}

func (f *fakeStore) CheckHandle(context.Context, string) error { return f.handleErr }

// failingImages fails every Stat with something other than a missing object.
type failingImages struct{ api.Images }

func (failingImages) Stat(context.Context, string) (blob.Object, error) {
	return blob.Object{}, errors.New("store down")
}

type harness struct {
	server   http.Handler
	accounts *fakeAccounts
	store    *fakeStore
	images   *blob.Local
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	images, err := blob.NewLocal(t.TempDir(), "http://cdn.test/blob", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = images.Close() })

	h := &harness{accounts: &fakeAccounts{}, store: newFakeStore(), images: images}
	h.server = h.serve(images)

	return h
}

func (h *harness) serve(images api.Images) http.Handler {
	return api.NewServer(
		api.NewService(h.accounts, h.store, h.store, images, userstest.Authenticator{},
			models.Preferences{Language: "en", Region: "US", Autoplay: true}),
		userstest.Authenticator{},
	)
}

// do sends a request, as caller when one is given, and decodes the JSON
// response into a map.
func (h *harness) do(
	t *testing.T,
	method, path string,
	body any,
	caller *uuid.UUID,
) (int, map[string]any) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	}

	req := httptest.NewRequestWithContext(t.Context(), method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if caller != nil {
		req.Header.Set("Authorization", "Bearer "+caller.String())
	}

	rec := httptest.NewRecorder()
	h.server.ServeHTTP(rec, req)

	var out map[string]any
	if rec.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	}

	return rec.Code, out
}

func (h *harness) withProfile(country *string) uuid.UUID {
	id := uuid.NewV7()
	h.store.profiles[id] = &models.Profile{
		ID: id, DisplayName: "Ada", Country: country,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	return id
}

func (h *harness) withChannel(owner uuid.UUID) *models.Channel {
	c := &models.Channel{
		ID:      uuid.NewV7(),
		OwnerID: owner,
		Handle:  "@Ada",
		Title:   "Ada",
		Keywords: []string{
			"maths",
		},
		Links: []models.ChannelLink{{Title: "Site", URL: "https://ada.example"}},
		Country: ptr(
			"GB",
		),
		Description: ptr("engines"),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	h.store.channels[c.ID] = c
	return c
}

func ptr[T any](v T) *T { return &v }

var registrationBody = map[string]any{
	"username": "ada", "password": "a long enough password", "displayName": "Ada", "country": "gb",
}

func TestRegister(t *testing.T) {
	h := newHarness(t)

	code, body := h.do(t, http.MethodPost, "/users", registrationBody, nil)
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, "Ada", body["displayName"])
	assert.Equal(t, "GB", body["country"], "the country code is normalised")

	require.Len(t, h.accounts.registered, 1)
	assert.Equal(t, "ada", h.accounts.registered[0].Username)
	assert.Equal(t, "a long enough password", h.accounts.registered[0].Password)
}

func TestRegisterValidation(t *testing.T) {
	h := newHarness(t)

	code, body := h.do(t, http.MethodPost, "/users",
		map[string]any{"username": "ada", "password": "short", "displayName": "Ada"}, nil)
	assert.Equal(t, http.StatusUnprocessableEntity, code, body)
	assert.Empty(t, h.accounts.registered, "the handler never runs")
}

func TestRegisterReconnectsWithAToken(t *testing.T) {
	h := newHarness(t)
	orphan := uuid.NewV7()

	code, body := h.do(t, http.MethodPost, "/users", registrationBody, &orphan)
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, orphan.String(), body["id"])
	assert.Equal(t, []uuid.UUID{orphan}, h.accounts.reconnected)
	assert.Empty(t, h.accounts.registered, "no second credential is created")
}

func TestRegisterRefusesABadToken(t *testing.T) {
	h := newHarness(t)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/users",
		strings.NewReader(
			`{"username":"ada","password":"a long enough password","displayName":"Ada"}`,
		),
	)
	req.Header.Set("Authorization", "Bearer not-a-token")
	rec := httptest.NewRecorder()
	h.server.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Empty(t, h.accounts.registered, "a presented token is never silently ignored")
	assert.Empty(t, h.accounts.reconnected)
}

func TestRegisterFailures(t *testing.T) {
	cases := map[string]struct {
		err    error
		status int
		detail string
	}{
		"username taken": {models.ErrUsernameTaken, http.StatusConflict, "sign in with it"},
		"already registered": {
			models.ErrProfileExists,
			http.StatusConflict,
			"already registered",
		},
		"account deleted": {models.ErrAccountErased, http.StatusConflict, "deleted"},
		"credential failed": {
			models.ErrCredentialUnavailable,
			http.StatusServiceUnavailable,
			"nothing was kept",
		},
		"compensated": {
			models.ErrRegistrationCompensated,
			http.StatusServiceUnavailable,
			"nothing was kept",
		},
		"compensation failed": {
			models.ErrRegistrationIncomplete,
			http.StatusServiceUnavailable,
			"access token",
		},
		"something else broken": {errors.New("boom"), http.StatusInternalServerError, ""},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.accounts.err = tc.err

			code, body := h.do(t, http.MethodPost, "/users", registrationBody, nil)
			assert.Equal(t, tc.status, code)
			if tc.detail != "" {
				assert.Contains(t, body["detail"], tc.detail)
			} else {
				assert.NotContains(t, mustJSON(t, body), "boom", "a 500 withholds its cause")
			}
		})
	}
}

func TestOwnProfile(t *testing.T) {
	h := newHarness(t)
	id := h.withProfile(ptr("GB"))
	h.store.profiles[id].Avatar = &models.Image{
		Key:     "images/channels/x/avatar.jpg",
		Version: time.UnixMilli(42),
	}

	code, body := h.do(t, http.MethodGet, "/users/me", nil, &id)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, id.String(), body["id"])
	assert.Equal(t, "GB", body["country"])
	assert.Equal(t, "http://cdn.test/blob/images/channels/x/avatar.jpg?v=42", body["avatarUrl"])

	code, _ = h.do(t, http.MethodGet, "/users/me", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, code)

	stranger := uuid.NewV7()
	code, _ = h.do(t, http.MethodGet, "/users/me", nil, &stranger)
	assert.Equal(t, http.StatusNotFound, code)
}

func TestUpdateOwnProfile(t *testing.T) {
	h := newHarness(t)
	id := h.withProfile(nil)

	code, body := h.do(t, http.MethodPatch, "/users/me",
		map[string]any{"displayName": "Ada L.", "description": nil, "country": "fr"}, &id)
	require.Equal(t, http.StatusOK, code, body)

	u := h.store.lastProfileUpdate
	assert.Equal(t, "Ada L.", *u.DisplayName)
	assert.Equal(t, models.Cleared[string](), u.Description, "null clears")
	assert.Equal(t, models.Set("FR"), u.Country)
	assert.Equal(t, "FR", body["country"])

	code, body = h.do(t, http.MethodPatch, "/users/me", map[string]any{"description": "x"}, &id)
	require.Equal(t, http.StatusOK, code)
	assert.Nil(t, h.store.lastProfileUpdate.DisplayName, "absent is left alone")
	assert.Equal(t, models.Field[string]{}, h.store.lastProfileUpdate.Country)
	assert.Equal(t, "x", body["description"])
	assert.Equal(t, "FR", body["country"], "the country is kept")

	// Clearing the country leaves the description, and the answer has no
	// country at all: not "", not null.
	code, body = h.do(t, http.MethodPatch, "/users/me", map[string]any{"country": nil}, &id)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, models.Cleared[string](), h.store.lastProfileUpdate.Country, "null clears")
	assert.Equal(t, models.Field[string]{}, h.store.lastProfileUpdate.Description)
	assert.NotContains(t, body, "country")
	assert.Equal(t, "x", body["description"])

	// The same for the description, which is declared nullable too.
	code, body = h.do(t, http.MethodPatch, "/users/me", map[string]any{"description": nil}, &id)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, models.Cleared[string](), h.store.lastProfileUpdate.Description, "null clears")
	assert.Equal(t, models.Field[string]{}, h.store.lastProfileUpdate.Country)
	assert.NotContains(t, body, "description")
	assert.NotContains(t, body, "country")

	code, body = h.do(t, http.MethodPatch, "/users/me", map[string]any{"country": "f"}, &id)
	assert.Equal(t, http.StatusUnprocessableEntity, code, "a country given is still two letters")
	assert.Contains(t, mustJSON(t, body), "country")

	code, body = h.do(t, http.MethodPatch, "/users/me", map[string]any{"displayName": nil}, &id)
	assert.Equal(t, http.StatusUnprocessableEntity, code, body)

	code, _ = h.do(t, http.MethodPatch, "/users/me", map[string]any{}, &id)
	assert.Equal(t, http.StatusUnprocessableEntity, code, "minProperties is 1")
}

func TestDeleteOwnAccount(t *testing.T) {
	h := newHarness(t)
	id := h.withProfile(nil)

	code, body := h.do(t, http.MethodDelete, "/users/me", nil, &id)
	require.Equal(t, http.StatusAccepted, code, "accepted, not done: the cascade is an event")
	assert.NotEmpty(t, body["message"])
	assert.Equal(t, []uuid.UUID{id}, h.accounts.deleted)

	h.accounts.err = errors.New("database down")
	code, _ = h.do(t, http.MethodDelete, "/users/me", nil, &id)
	assert.Equal(t, http.StatusInternalServerError, code)
}

func TestPreferences(t *testing.T) {
	h := newHarness(t)
	id := h.withProfile(ptr("ZA"))

	code, body := h.do(t, http.MethodGet, "/users/me/preferences", nil, &id)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "en", body["language"])
	assert.Equal(t, "ZA", body["region"], "the default region is the viewer's country")
	assert.Equal(t, true, body["autoplay"])
	assert.NotContains(t, body, "defaultQuality")

	prefs := map[string]any{
		"language": "en-GB", "region": "gb", "restrictedMode": true, "autoplay": false,
		"defaultQuality": "1080p", "defaultPlaybackRate": 1.25,
	}
	code, body = h.do(t, http.MethodPut, "/users/me/preferences", prefs, &id)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "GB", body["region"])
	assert.Equal(t, "1080p", body["defaultQuality"])
	assert.InDelta(t, 1.25, body["defaultPlaybackRate"], 0.001)

	code, body = h.do(t, http.MethodGet, "/users/me/preferences", nil, &id)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, body["restrictedMode"], "what was stored")

	stranger := uuid.NewV7()
	code, _ = h.do(t, http.MethodGet, "/users/me/preferences", nil, &stranger)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = h.do(t, http.MethodPut, "/users/me/preferences", prefs, &stranger)
	assert.Equal(t, http.StatusNotFound, code)

	h.store.err = errors.New("database down")
	code, _ = h.do(t, http.MethodGet, "/users/me/preferences", nil, &id)
	assert.Equal(t, http.StatusInternalServerError, code)
}

// A property with no value is left out of every answer, never sent as null:
// the response schemas declare these optional but not nullable, and a client
// that validates responses would refuse the whole body.
func TestUnsetPropertiesAreAbsent(t *testing.T) {
	h := newHarness(t)
	id := h.withProfile(nil)
	c := &models.Channel{ID: uuid.NewV7(), OwnerID: id, Handle: "@Ada", Title: "Ada"}
	h.store.channels[c.ID] = c
	h.store.prefs[id] = &models.Preferences{Language: "en", Region: "GB"}

	answers := map[string][]string{
		"/users/me":             {"description", "country", "avatarUrl"},
		"/users/" + id.String(): {"description", "avatarUrl"},
		"/channels/" + c.ID.String(): {
			"description",
			"country",
			"avatarUrl",
			"bannerUrl",
		},
		"/channels/" + c.ID.String() + "/about": {"description", "country", "links"},
		"/users/me/preferences":                 {"defaultQuality", "defaultPlaybackRate"},
	}
	for path, absent := range answers {
		t.Run(path, func(t *testing.T) {
			code, body := h.do(t, http.MethodGet, path, nil, &id)
			require.Equal(t, http.StatusOK, code, body)
			for _, property := range absent {
				assert.NotContains(t, body, property)
			}
		})
	}
}

func TestPublicProfile(t *testing.T) {
	h := newHarness(t)
	id := h.withProfile(ptr("GB"))
	h.store.profiles[id].Description = ptr("mathematician")

	code, body := h.do(t, http.MethodGet, "/users/"+id.String(), nil, nil)
	require.Equal(t, http.StatusOK, code, "anonymous viewing")
	assert.Equal(t, "Ada", body["displayName"])
	assert.Equal(t, "mathematician", body["description"])
	assert.NotContains(t, body, "country", "nothing the owner did not publish")
	assert.NotContains(t, body, "createdAt")

	code, _ = h.do(t, http.MethodGet, "/users/"+uuid.NewV7().String(), nil, nil)
	assert.Equal(t, http.StatusNotFound, code)

	code, _ = h.do(t, http.MethodGet, "/users/not-a-uuid", nil, nil)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
}

func TestCreateChannel(t *testing.T) {
	h := newHarness(t)
	id := h.withProfile(nil)

	code, body := h.do(t, http.MethodPost, "/channels",
		map[string]any{"handle": "@Ada", "title": "Ada", "description": "engines"}, &id)
	require.Equal(t, http.StatusCreated, code, body)
	assert.Equal(t, "@Ada", body["handle"])
	assert.Equal(t, "engines", body["description"])

	code, _ = h.do(
		t,
		http.MethodPost,
		"/channels",
		map[string]any{"handle": "ada", "title": "Ada"},
		&id,
	)
	assert.Equal(t, http.StatusUnprocessableEntity, code, "the pattern needs the @")
}

func TestCreateChannelFailures(t *testing.T) {
	cases := map[string]struct {
		err    error
		status int
	}{
		"handle unavailable": {
			&models.HandleUnavailableError{Handle: "@Ada", Reason: models.HandleTaken},
			http.StatusConflict,
		},
		"second channel": {models.ErrChannelExists, http.StatusConflict},
		"no profile":     {models.ErrNotFound, http.StatusNotFound},
		"database down":  {errors.New("boom"), http.StatusInternalServerError},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := h.withProfile(nil)
			h.store.err = tc.err

			code, body := h.do(
				t,
				http.MethodPost,
				"/channels",
				map[string]any{"handle": "@Ada", "title": "Ada"},
				&id,
			)
			assert.Equal(t, tc.status, code)
			if name == "handle unavailable" {
				assert.Equal(t, "taken", body["reason"])
			}
		})
	}
}

func TestGetChannel(t *testing.T) {
	h := newHarness(t)
	c := h.withChannel(h.withProfile(nil))

	code, body := h.do(t, http.MethodGet, "/channels/"+c.ID.String(), nil, nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "@Ada", body["handle"])
	assert.Equal(t, []any{"maths"}, body["keywords"])
	assert.Equal(t, "GB", body["country"])
	assert.Len(t, body["links"], 1)
	assert.NotContains(t, body, "avatarUrl", "no branding yet")

	code, _ = h.do(t, http.MethodGet, "/channels/"+uuid.NewV7().String(), nil, nil)
	assert.Equal(t, http.StatusNotFound, code)
}

func TestOwnChannel(t *testing.T) {
	h := newHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	// Someone else's, never answered: a handle of its own, so the handle
	// tells the two apart as well as the id.
	h.withChannel(h.withProfile(nil)).Handle = "@Grace"

	code, body := h.do(t, http.MethodGet, "/users/me/channel", nil, &owner)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, c.ID.String(), body["id"])
	assert.Equal(t, "@Ada", body["handle"])
	assert.Equal(t, "GB", body["country"])
	assert.Len(t, body["links"], 1, "the whole channel, as GET /channels/{id} answers it")

	none := h.withProfile(nil)
	code, body = h.do(t, http.MethodGet, "/users/me/channel", nil, &none)
	assert.Equal(t, http.StatusNotFound, code, "no channel yet")
	// A problem document, which is how a client tells "no channel" from a
	// route this backend does not have (a plain-text 404 from the mux).
	assert.Equal(t, "not_found", body["type"])
	assert.Equal(t, "you have no channel", body["detail"])

	code, _ = h.do(t, http.MethodGet, "/users/me/channel", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, code)

	h.store.err = errors.New("database down")
	code, body = h.do(t, http.MethodGet, "/users/me/channel", nil, &owner)
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.NotContains(t, mustJSON(t, body), "database down", "a 500 withholds its cause")
}

func TestChannelAbout(t *testing.T) {
	h := newHarness(t)
	c := h.withChannel(h.withProfile(nil))

	code, body := h.do(t, http.MethodGet, "/channels/"+c.ID.String()+"/about", nil, nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "engines", body["description"])
	assert.Equal(t, "GB", body["country"])
	assert.NotEmpty(t, body["joinedAt"])
	assert.Equal(
		t,
		[]any{map[string]any{"title": "Site", "url": "https://ada.example"}},
		body["links"],
	)

	code, _ = h.do(t, http.MethodGet, "/channels/"+uuid.NewV7().String()+"/about", nil, nil)
	assert.Equal(t, http.StatusNotFound, code)
}

func TestChannelByHandle(t *testing.T) {
	h := newHarness(t)
	c := h.withChannel(h.withProfile(nil))

	code, body := h.do(t, http.MethodGet, "/handles/@ada", nil, nil)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, c.ID.String(), body["id"])

	code, body = h.do(t, http.MethodGet, "/handles/@nobody", nil, nil)
	assert.Equal(t, http.StatusNotFound, code)
	assert.Contains(t, body["detail"], "@nobody")

	code, _ = h.do(t, http.MethodGet, "/handles/nobody", nil, nil)
	assert.Equal(t, http.StatusUnprocessableEntity, code)

	h.store.err = errors.New("database down")
	code, _ = h.do(t, http.MethodGet, "/handles/@ada", nil, nil)
	assert.Equal(t, http.StatusInternalServerError, code)
}

func TestUpdateChannel(t *testing.T) {
	h := newHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	path := "/channels/" + c.ID.String()

	code, body := h.do(t, http.MethodPatch, path, map[string]any{
		"title": "Ada's engines", "description": nil, "keywords": []string{"a", "b"},
		"links": []map[string]string{{"title": "Blog", "url": "https://blog.example"}},
	}, &owner)
	require.Equal(t, http.StatusOK, code, body)

	u := h.store.lastChannelUpdate
	assert.Equal(t, "Ada's engines", *u.Title)
	assert.Equal(t, models.Cleared[string](), u.Description)
	assert.Equal(t, []string{"a", "b"}, *u.Keywords)
	assert.Equal(t, []models.ChannelLink{{Title: "Blog", URL: "https://blog.example"}}, *u.Links)

	code, _ = h.do(t, http.MethodPatch, path, map[string]any{"keywords": nil, "links": nil}, &owner)
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, *h.store.lastChannelUpdate.Keywords, "null clears a list")
	assert.Empty(t, *h.store.lastChannelUpdate.Links)
	assert.Nil(t, h.store.lastChannelUpdate.Title)

	code, _ = h.do(t, http.MethodPatch, path, map[string]any{"title": nil}, &owner)
	assert.Equal(t, http.StatusUnprocessableEntity, code)

	stranger := uuid.NewV7()
	code, _ = h.do(t, http.MethodPatch, path, map[string]any{"title": "Mine now"}, &stranger)
	assert.Equal(t, http.StatusForbidden, code)

	code, _ = h.do(t, http.MethodPatch, path, map[string]any{"title": "x"}, nil)
	assert.Equal(t, http.StatusUnauthorized, code)

	code, _ = h.do(
		t,
		http.MethodPatch,
		"/channels/"+uuid.NewV7().String(),
		map[string]any{"title": "x"},
		&owner,
	)
	assert.Equal(t, http.StatusNotFound, code)
}

func TestReplaceBranding(t *testing.T) {
	h := newHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	path := "/channels/" + c.ID.String() + "/branding"
	avatar := blob.Keys.ChannelImage(c.ID.String(), "avatar")
	banner := blob.Keys.ChannelImage(c.ID.String(), "banner")
	branding := map[string]any{"avatarKey": avatar, "bannerKey": banner}

	// Nothing uploaded yet.
	code, body := h.do(t, http.MethodPut, path, branding, &owner)
	require.Equal(t, http.StatusUnprocessableEntity, code, body)
	assert.Contains(t, mustJSON(t, body), "not_uploaded")

	for _, key := range []string{avatar, banner} {
		_, err := h.images.Put(
			t.Context(),
			key,
			strings.NewReader("jpeg"),
			blob.PutOptions{ContentType: "image/jpeg", Size: 4},
		)
		require.NoError(t, err)
	}

	code, body = h.do(t, http.MethodPut, path, branding, &owner)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "http://cdn.test/blob/"+avatar+"?v=1700000000000", body["avatarUrl"])
	assert.Equal(t, "http://cdn.test/blob/"+banner+"?v=1700000000000", body["bannerUrl"])

	// Another channel's keys are refused, so branding cannot point elsewhere.
	other := blob.Keys.ChannelImage(uuid.NewV7().String(), "avatar")
	code, body = h.do(
		t,
		http.MethodPut,
		path,
		map[string]any{"avatarKey": other, "bannerKey": banner},
		&owner,
	)
	require.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Contains(t, mustJSON(t, body), "key_mismatch")

	stranger := uuid.NewV7()
	code, _ = h.do(t, http.MethodPut, path, branding, &stranger)
	assert.Equal(t, http.StatusForbidden, code)
}

func TestReplaceBrandingOneImage(t *testing.T) {
	h := newHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	path := "/channels/" + c.ID.String() + "/branding"
	avatar := blob.Keys.ChannelImage(c.ID.String(), "avatar")
	banner := blob.Keys.ChannelImage(c.ID.String(), "banner")

	// Only the avatar is uploaded: a banner that was never sent is not
	// looked for.
	_, err := h.images.Put(t.Context(), avatar, strings.NewReader("jpeg"),
		blob.PutOptions{ContentType: "image/jpeg", Size: 4})
	require.NoError(t, err)

	code, body := h.do(t, http.MethodPut, path, map[string]any{"avatarKey": avatar}, &owner)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "http://cdn.test/blob/"+avatar+"?v=1700000000000", body["avatarUrl"])
	assert.NotContains(t, body, "bannerUrl", "the channel had no banner and still has none")
	require.NotNil(t, h.store.lastBranding[0])
	assert.Equal(t, avatar, *h.store.lastBranding[0])
	assert.Nil(t, h.store.lastBranding[1], "an omitted key keeps the image")

	_, err = h.images.Put(t.Context(), banner, strings.NewReader("png"),
		blob.PutOptions{ContentType: "image/png", Size: 3})
	require.NoError(t, err)

	code, body = h.do(t, http.MethodPut, path, map[string]any{"bannerKey": banner}, &owner)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "http://cdn.test/blob/"+banner+"?v=1700000000000", body["bannerUrl"])
	assert.Contains(t, body, "avatarUrl", "the avatar is kept")
	assert.Nil(t, h.store.lastBranding[0])
	require.NotNil(t, h.store.lastBranding[1])
	assert.Equal(t, banner, *h.store.lastBranding[1])

	// A lone key is still checked: another channel's is refused.
	other := blob.Keys.ChannelImage(uuid.NewV7().String(), "banner")
	code, body = h.do(t, http.MethodPut, path, map[string]any{"bannerKey": other}, &owner)
	require.Equal(t, http.StatusUnprocessableEntity, code, body)
	assert.Contains(t, mustJSON(t, body), "key_mismatch")
}

func TestReplaceBrandingRefusals(t *testing.T) {
	h := newHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	path := "/channels/" + c.ID.String() + "/branding"
	avatar := blob.Keys.ChannelImage(c.ID.String(), "avatar")
	_, err := h.images.Put(t.Context(), avatar, strings.NewReader("jpeg"),
		blob.PutOptions{ContentType: "image/jpeg", Size: 4})
	require.NoError(t, err)

	cases := map[string]struct {
		body map[string]any
		slug string
		loc  []any
	}{
		"no keys":       {map[string]any{}, "too_short", []any{"body"}},
		"only unknowns": {map[string]any{"logoKey": avatar}, "missing", []any{"body"}},
		"null avatar": {
			map[string]any{"avatarKey": nil},
			"not_nullable",
			[]any{"body", "avatarKey"},
		},
		"null banner": {
			map[string]any{"avatarKey": avatar, "bannerKey": nil},
			"not_nullable",
			[]any{"body", "bannerKey"},
		},
		"empty key": {
			map[string]any{"avatarKey": ""},
			"string_too_short",
			[]any{"body", "avatarKey"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h.store.lastBranding = [2]*string{}

			code, body := h.do(t, http.MethodPut, path, tc.body, &owner)
			require.Equal(t, http.StatusUnprocessableEntity, code, body)

			errs, _ := body["errors"].([]any)
			require.Len(t, errs, 1, body)
			first, _ := errs[0].(map[string]any)
			assert.Equal(t, tc.slug, first["type"])
			assert.Equal(t, tc.loc, first["loc"])
			assert.Equal(t, [2]*string{}, h.store.lastBranding, "nothing recorded")
		})
	}
}

func TestReplaceBrandingStorageFailure(t *testing.T) {
	h := newHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	h.server = h.serve(failingImages{Images: h.images})

	code, _ := h.do(t, http.MethodPut, "/channels/"+c.ID.String()+"/branding", map[string]any{
		"avatarKey": blob.Keys.ChannelImage(c.ID.String(), "avatar"),
		"bannerKey": blob.Keys.ChannelImage(c.ID.String(), "banner"),
	}, &owner)
	assert.Equal(t, http.StatusInternalServerError, code)
}

func TestReplaceBrandingChannelGone(t *testing.T) {
	h := newHarness(t)
	owner := h.withProfile(nil)
	c := h.withChannel(owner)
	for _, kind := range []string{"avatar", "banner"} {
		_, err := h.images.Put(t.Context(), blob.Keys.ChannelImage(c.ID.String(), kind),
			strings.NewReader("jpeg"), blob.PutOptions{Size: 4})
		require.NoError(t, err)
	}

	// Deleted between the ownership check and the write.
	h.server = h.serve(deletingImages{Local: h.images, store: h.store, id: c.ID})
	code, _ := h.do(t, http.MethodPut, "/channels/"+c.ID.String()+"/branding", map[string]any{
		"avatarKey": blob.Keys.ChannelImage(c.ID.String(), "avatar"),
		"bannerKey": blob.Keys.ChannelImage(c.ID.String(), "banner"),
	}, &owner)
	assert.Equal(t, http.StatusNotFound, code)
}

type deletingImages struct {
	*blob.Local
	store *fakeStore
	id    uuid.UUID
}

func (d deletingImages) Stat(ctx context.Context, key string) (blob.Object, error) {
	delete(d.store.channels, d.id)
	return d.Local.Stat(ctx, key)
}

func TestCheckHandle(t *testing.T) {
	h := newHarness(t)
	id := h.withProfile(nil)

	code, body := h.do(t, http.MethodGet, "/handles/@ada/available", nil, &id)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, true, body["available"])
	assert.Equal(t, "@ada", body["handle"])
	assert.NotContains(t, body, "reason")

	h.store.handleErr = &models.HandleUnavailableError{
		Handle: "@ada",
		Reason: models.HandleRecentlyReleased,
	}
	code, body = h.do(t, http.MethodGet, "/handles/@ada/available", nil, &id)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, body["available"])
	assert.Equal(t, "recently-released", body["reason"])

	h.store.handleErr = errors.New("database down")
	code, _ = h.do(t, http.MethodGet, "/handles/@ada/available", nil, &id)
	assert.Equal(t, http.StatusInternalServerError, code)

	code, _ = h.do(t, http.MethodGet, "/handles/@ada/available", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, code)
}

// Handlers reached on an optional-auth endpoint, or called directly, still
// refuse a request with no caller where one is needed.
func TestHandlersRequireACaller(t *testing.T) {
	h := newHarness(t)
	s := api.NewService(
		h.accounts,
		h.store,
		h.store,
		h.images,
		userstest.Authenticator{},
		models.Preferences{},
	)
	ctx := t.Context()

	calls := map[string]func() error{
		"GetOwnProfile":      func() error { _, err := s.GetOwnProfile(ctx, api.GetOwnProfileRequest{}); return err },
		"UpdateOwnProfile":   func() error { _, err := s.UpdateOwnProfile(ctx, api.UpdateOwnProfileRequest{}); return err },
		"DeleteOwnAccount":   func() error { _, err := s.DeleteOwnAccount(ctx, api.DeleteOwnAccountRequest{}); return err },
		"GetPreferences":     func() error { _, err := s.GetPreferences(ctx, api.GetPreferencesRequest{}); return err },
		"ReplacePreferences": func() error { _, err := s.ReplacePreferences(ctx, api.ReplacePreferencesRequest{}); return err },
		"GetOwnChannel":      func() error { _, err := s.GetOwnChannel(ctx, api.GetOwnChannelRequest{}); return err },
		"CreateChannel":      func() error { _, err := s.CreateChannel(ctx, api.CreateChannelRequest{}); return err },
		"UpdateChannel":      func() error { _, err := s.UpdateChannel(ctx, api.UpdateChannelRequest{}); return err },
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			require.Error(t, call())
		})
	}
}

func TestImageURL(t *testing.T) {
	plain := staticURL("https://cdn.test/a.jpg")
	signed := staticURL("https://cdn.test/a.jpg?sig=1")

	assert.Equal(t, "https://cdn.test/a.jpg", api.ImageURL(plain, &models.Image{Key: "a"}),
		"an unversioned image has no version to add")
	assert.Equal(
		t,
		"https://cdn.test/a.jpg?v=5",
		api.ImageURL(plain, &models.Image{Key: "a", Version: time.UnixMilli(5)}),
	)
	assert.Equal(
		t,
		"https://cdn.test/a.jpg?sig=1&v=5",
		api.ImageURL(signed, &models.Image{Key: "a", Version: time.UnixMilli(5)}),
	)
}

type staticURL string

func (s staticURL) PublicURL(string) string { return string(s) }

func mustJSON(t *testing.T, v any) string {
	t.Helper()

	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}
