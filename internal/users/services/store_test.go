package services_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/users/models"
	"github.com/franco-grobler/streamy-backend/internal/users/services"
	"github.com/franco-grobler/streamy-backend/internal/users/userstest"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

type fixture struct {
	db       *pgtest.DB
	store    *services.Store
	accounts *services.Accounts
	auth     *userstest.Auth
	images   *fakeImages
}

type fakeImages struct {
	deleted []string
	err     error
}

func (f *fakeImages) Delete(_ context.Context, key string) error {
	f.deleted = append(f.deleted, key)
	return f.err
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	db := userstest.NewDB(t)
	ob, err := outbox.New("users")
	require.NoError(t, err)

	auth := &userstest.Auth{}
	images := &fakeImages{}

	return &fixture{
		db: db,
		store: services.NewStore(db.DB, ob, services.HandleRules{
			Reserved:  []string{"@Streamy"},
			Retention: time.Hour,
		}),
		accounts: services.NewAccounts(db.DB, ob, auth, images, services.AccountsOptions{
			OrphanGrace:     time.Hour,
			CleanupInterval: time.Minute,
		}),
		auth:   auth,
		images: images,
	}
}

// register creates a user with a profile through the saga.
func (f *fixture) register(t *testing.T, name string, country *string) *models.Profile {
	t.Helper()

	p, err := f.accounts.Register(t.Context(), models.Registration{
		Username: name, Password: "a long enough password",
		NewProfile: models.NewProfile{DisplayName: name, Country: country},
	})
	require.NoError(t, err)

	return p
}

func ptr[T any](v T) *T { return &v }

func TestProfileReadAndUpdate(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	p := f.register(t, "ada", ptr("GB"))

	got, err := f.store.GetProfile(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, "ada", got.DisplayName)
	assert.Equal(t, "GB", *got.Country)
	assert.Nil(t, got.Description)
	assert.Nil(t, got.Avatar, "no channel, so no avatar")

	updated, err := f.store.UpdateProfile(ctx, p.ID, models.ProfileUpdate{
		DisplayName: ptr("Ada L."),
		Description: models.Set("mathematician"),
	})
	require.NoError(t, err)
	assert.Equal(t, "Ada L.", updated.DisplayName)
	assert.Equal(t, "mathematician", *updated.Description)
	assert.Equal(t, "GB", *updated.Country, "an absent field is left alone")

	cleared, err := f.store.UpdateProfile(ctx, p.ID, models.ProfileUpdate{
		Description: models.Cleared[string](),
		Country:     models.Cleared[string](),
	})
	require.NoError(t, err)
	assert.Nil(t, cleared.Description)
	assert.Nil(t, cleared.Country)
	assert.Equal(t, "Ada L.", cleared.DisplayName)

	// Read back afresh: both are NULL in the row, not empty strings.
	reread, err := f.store.GetProfile(ctx, p.ID)
	require.NoError(t, err)
	assert.Nil(t, reread.Description, "a cleared description reads back as none")
	assert.Nil(t, reread.Country, "a cleared country reads back as none")

	// No channel, so a country change publishes nothing.
	assert.Empty(t, userstest.Only[userscontract.UsersChannelUpdated](t,
		userstest.Events(t, f.db), userscontract.SubjectChannelUpdated))
}

func TestProfileMissing(t *testing.T) {
	f := newFixture(t)
	missing := uuid.NewV7()

	_, err := f.store.GetProfile(t.Context(), missing)
	require.ErrorIs(t, err, models.ErrNotFound)

	_, err = f.store.UpdateProfile(
		t.Context(),
		missing,
		models.ProfileUpdate{DisplayName: ptr("x")},
	)
	require.ErrorIs(t, err, models.ErrNotFound)

	_, err = f.store.ReplacePreferences(
		t.Context(),
		missing,
		models.Preferences{Language: "en", Region: "US"},
	)
	require.ErrorIs(t, err, models.ErrNotFound)
}

func TestCountryChangeUpdatesTheChannel(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	p := f.register(t, "ada", ptr("GB"))
	c, err := f.store.CreateChannel(ctx, p.ID, models.NewChannel{Handle: "@Ada", Title: "Ada"})
	require.NoError(t, err)
	assert.Equal(t, "GB", *c.Country, "a channel's country is its owner's")

	// The same country again is not a change.
	_, err = f.store.UpdateProfile(ctx, p.ID, models.ProfileUpdate{Country: models.Set("GB")})
	require.NoError(t, err)
	_, err = f.store.UpdateProfile(ctx, p.ID, models.ProfileUpdate{Country: models.Set("FR")})
	require.NoError(t, err)

	updates := userstest.Only[userscontract.UsersChannelUpdated](t,
		userstest.Events(t, f.db), userscontract.SubjectChannelUpdated)
	require.Len(t, updates, 1)
	assert.Equal(t, c.ID.String(), updates[0].GetChannelId())
	assert.Equal(t, []userscontract.ChannelField{userscontract.ChannelField_CHANNEL_FIELD_COUNTRY},
		updates[0].GetChangedFields())

	c, err = f.store.GetChannel(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, "FR", *c.Country)

	// Clearing it is a change too, once: clearing nothing is not.
	noCountry := models.ProfileUpdate{Country: models.Cleared[string]()}
	_, err = f.store.UpdateProfile(ctx, p.ID, noCountry)
	require.NoError(t, err)
	_, err = f.store.UpdateProfile(ctx, p.ID, noCountry)
	require.NoError(t, err)

	updates = userstest.Only[userscontract.UsersChannelUpdated](t,
		userstest.Events(t, f.db), userscontract.SubjectChannelUpdated)
	require.Len(t, updates, 2)
	assert.Equal(t, []userscontract.ChannelField{userscontract.ChannelField_CHANNEL_FIELD_COUNTRY},
		updates[1].GetChangedFields())

	c, err = f.store.GetChannel(ctx, c.ID)
	require.NoError(t, err)
	assert.Nil(t, c.Country, "the channel has no country once its owner has none")
}

func TestPreferences(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	p := f.register(t, "ada", nil)

	none, err := f.store.GetPreferences(ctx, p.ID)
	require.NoError(t, err)
	assert.Nil(t, none, "nothing saved yet")

	full := models.Preferences{
		Language: "en-GB", Region: "GB", RestrictedMode: true, Autoplay: false,
		DefaultQuality: ptr("720p"), DefaultPlaybackRate: ptr(float32(1.5)),
	}
	_, err = f.store.ReplacePreferences(ctx, p.ID, full)
	require.NoError(t, err)

	got, err := f.store.GetPreferences(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, full, *got)

	// A replacement drops what it does not carry.
	bare := models.Preferences{Language: "fr", Region: "FR", Autoplay: true}
	_, err = f.store.ReplacePreferences(ctx, p.ID, bare)
	require.NoError(t, err)

	got, err = f.store.GetPreferences(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, bare, *got)
}

func TestRestrictedModes(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	unsaved := f.register(t, "ada", nil)
	on := f.register(t, "bob", nil)
	off := f.register(t, "cy", nil)
	unknown := uuid.NewV7()

	_, err := f.store.ReplacePreferences(ctx, on.ID,
		models.Preferences{Language: "en", Region: "GB", RestrictedMode: true})
	require.NoError(t, err)
	_, err = f.store.ReplacePreferences(ctx, off.ID,
		models.Preferences{Language: "en", Region: "GB", RestrictedMode: false})
	require.NoError(t, err)

	ids := []uuid.UUID{unsaved.ID, on.ID, off.ID, on.ID, unknown}

	got, err := f.store.RestrictedModes(ctx, ids, false)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]bool{unsaved.ID: false, on.ID: true, off.ID: false}, got,
		"a duplicate collapses and a viewer with no profile is absent")

	got, err = f.store.RestrictedModes(ctx, ids, true)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]bool{unsaved.ID: true, on.ID: true, off.ID: false}, got,
		"the fallback applies only to a viewer who never saved preferences")

	got, err = f.store.RestrictedModes(ctx, []uuid.UUID{unknown}, true)
	require.NoError(t, err)
	assert.Empty(t, got, "no profile at all")
}

func TestCreateChannel(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	p := f.register(t, "ada", nil)

	c, err := f.store.CreateChannel(ctx, p.ID, models.NewChannel{
		Handle: "@Ada.Codes", Title: "Ada codes", Description: ptr("engines"),
	})
	require.NoError(t, err)
	assert.Equal(t, "@Ada.Codes", c.Handle, "the original case is kept for display")
	assert.Equal(t, p.ID, c.OwnerID)
	assert.Equal(t, "engines", *c.Description)
	assert.Empty(t, c.Keywords)
	assert.Nil(t, c.Country)

	created := userstest.Only[userscontract.UsersChannelCreated](t,
		userstest.Events(t, f.db), userscontract.SubjectChannelCreated)
	require.Len(t, created, 1)
	assert.Equal(t, c.ID.String(), created[0].GetChannelId())
	assert.Equal(t, p.ID.String(), created[0].GetUserId())
	assert.Equal(t, "@Ada.Codes", created[0].GetHandle())
	assert.NotNil(t, created[0].GetOccurredAt())

	// The profile now shows the channel's avatar slot, still empty.
	_, err = f.store.CreateChannel(ctx, p.ID, models.NewChannel{Handle: "@other", Title: "Other"})
	require.ErrorIs(t, err, models.ErrChannelExists, "one channel per profile today")

	_, err = f.store.CreateChannel(
		ctx,
		uuid.NewV7(),
		models.NewChannel{Handle: "@ghost", Title: "Ghost"},
	)
	require.ErrorIs(t, err, models.ErrNotFound, "a channel needs a profile")
}

func TestHandleRules(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada := f.register(t, "ada", nil)
	bob := f.register(t, "bob", nil)

	_, err := f.store.CreateChannel(ctx, ada.ID, models.NewChannel{Handle: "@Ada", Title: "Ada"})
	require.NoError(t, err)

	cases := map[string]models.HandleReason{
		"@ada":     models.HandleTaken, // matching ignores case
		"@ADA":     models.HandleTaken,
		"@streamy": models.HandleReserved,
		"@...":     models.HandleInvalid,
		"@x":       models.HandleInvalid,
	}
	for handle, reason := range cases {
		t.Run(handle, func(t *testing.T) {
			var unavailable *models.HandleUnavailableError

			err := f.store.CheckHandle(ctx, handle)
			require.ErrorAs(t, err, &unavailable)
			assert.Equal(t, reason, unavailable.Reason)
			assert.Contains(t, err.Error(), string(reason))

			_, err = f.store.CreateChannel(
				ctx,
				bob.ID,
				models.NewChannel{Handle: handle, Title: "Bob"},
			)
			require.ErrorAs(t, err, &unavailable)
			assert.Equal(t, reason, unavailable.Reason)
		})
	}

	require.NoError(t, f.store.CheckHandle(ctx, "@bob"))
}

func TestReleasedHandlesAreRetained(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada := f.register(t, "ada", nil)
	bob := f.register(t, "bob", nil)

	_, err := f.store.CreateChannel(ctx, ada.ID, models.NewChannel{Handle: "@ada", Title: "Ada"})
	require.NoError(t, err)
	require.NoError(t, f.deliver(ctx, accountDeleted(t, ada.ID.String())))

	var unavailable *models.HandleUnavailableError
	require.ErrorAs(t, f.store.CheckHandle(ctx, "@ada"), &unavailable)
	assert.Equal(t, models.HandleRecentlyReleased, unavailable.Reason)

	_, err = f.store.CreateChannel(ctx, bob.ID, models.NewChannel{Handle: "@Ada", Title: "Bob"})
	require.ErrorAs(t, err, &unavailable)
	assert.Equal(t, models.HandleRecentlyReleased, unavailable.Reason)

	// Once the retention has passed the handle can be reclaimed.
	f.db.MustExec(t, `update users.handles set released_at = now() - interval '2 hours'`)
	require.NoError(t, f.store.CheckHandle(ctx, "@ada"))

	c, err := f.store.CreateChannel(ctx, bob.ID, models.NewChannel{Handle: "@Ada", Title: "Bob"})
	require.NoError(t, err)

	byHandle, err := f.store.GetChannelByHandle(ctx, "ada")
	require.NoError(t, err, "the leading @ is optional")
	assert.Equal(t, c.ID, byHandle.ID)
}

func TestChannelReads(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada := f.register(t, "ada", nil)
	bob := f.register(t, "bob", nil)

	a, err := f.store.CreateChannel(ctx, ada.ID, models.NewChannel{Handle: "@ada", Title: "Ada"})
	require.NoError(t, err)
	b, err := f.store.CreateChannel(ctx, bob.ID, models.NewChannel{Handle: "@bob", Title: "Bob"})
	require.NoError(t, err)

	missing := uuid.NewV7()
	found, err := f.store.GetChannels(ctx, []uuid.UUID{a.ID, b.ID, missing})
	require.NoError(t, err)
	assert.Len(t, found, 2, "a missing channel is absent, not an error")
	assert.Equal(t, "Ada", found[a.ID].Title)
	assert.Equal(t, "Bob", found[b.ID].Title)

	empty, err := f.store.GetChannels(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)

	mine, err := f.store.GetChannelForUser(ctx, bob.ID)
	require.NoError(t, err)
	assert.Equal(t, b.ID, mine.ID)

	_, err = f.store.GetChannelForUser(ctx, missing)
	require.ErrorIs(t, err, models.ErrNotFound)
	_, err = f.store.GetChannelByHandle(ctx, "@nobody")
	require.ErrorIs(t, err, models.ErrNotFound)
	_, err = f.store.GetChannel(ctx, missing)
	require.ErrorIs(t, err, models.ErrNotFound)
}

func TestUpdateChannel(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada := f.register(t, "ada", nil)
	c, err := f.store.CreateChannel(ctx, ada.ID, models.NewChannel{Handle: "@ada", Title: "Ada"})
	require.NoError(t, err)

	links := []models.ChannelLink{
		{Title: "Site", URL: "https://ada.example"},
		{Title: "Blog", URL: "https://blog.ada.example"},
	}
	updated, err := f.store.UpdateChannel(ctx, c.ID, models.ChannelUpdate{
		Title:       ptr("Ada's engines"),
		Description: models.Set("notes"),
		Keywords:    &[]string{"maths", "engines"},
		Links:       &links,
	})
	require.NoError(t, err)
	assert.Equal(t, "Ada's engines", updated.Title)
	assert.Equal(t, "notes", *updated.Description)
	assert.Equal(t, []string{"maths", "engines"}, updated.Keywords)
	assert.Equal(t, links, updated.Links, "links keep their order")

	// The same values again change nothing and publish nothing.
	_, err = f.store.UpdateChannel(
		ctx,
		c.ID,
		models.ChannelUpdate{Title: ptr("Ada's engines"), Links: &links},
	)
	require.NoError(t, err)

	// Clearing.
	cleared, err := f.store.UpdateChannel(ctx, c.ID, models.ChannelUpdate{
		Description: models.Cleared[string](),
		Keywords:    &[]string{},
		Links:       &[]models.ChannelLink{},
	})
	require.NoError(t, err)
	assert.Nil(t, cleared.Description)
	assert.Empty(t, cleared.Keywords)
	assert.Empty(t, cleared.Links)
	assert.Equal(t, "Ada's engines", cleared.Title)

	updates := userstest.Only[userscontract.UsersChannelUpdated](t,
		userstest.Events(t, f.db), userscontract.SubjectChannelUpdated)
	require.Len(t, updates, 2)
	assert.ElementsMatch(t, []userscontract.ChannelField{
		userscontract.ChannelField_CHANNEL_FIELD_TITLE,
		userscontract.ChannelField_CHANNEL_FIELD_DESCRIPTION,
		userscontract.ChannelField_CHANNEL_FIELD_KEYWORDS,
		userscontract.ChannelField_CHANNEL_FIELD_LINKS,
	}, updates[0].GetChangedFields())
	assert.ElementsMatch(t, []userscontract.ChannelField{
		userscontract.ChannelField_CHANNEL_FIELD_DESCRIPTION,
		userscontract.ChannelField_CHANNEL_FIELD_KEYWORDS,
		userscontract.ChannelField_CHANNEL_FIELD_LINKS,
	}, updates[1].GetChangedFields())

	_, err = f.store.UpdateChannel(ctx, uuid.NewV7(), models.ChannelUpdate{Title: ptr("x")})
	require.ErrorIs(t, err, models.ErrNotFound)
}

func TestReplaceBranding(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada := f.register(t, "ada", nil)
	c, err := f.store.CreateChannel(ctx, ada.ID, models.NewChannel{Handle: "@ada", Title: "Ada"})
	require.NoError(t, err)

	branded, err := f.store.ReplaceBranding(ctx, c.ID, ptr("avatar-key"), ptr("banner-key"))
	require.NoError(t, err)
	require.NotNil(t, branded.Avatar)
	require.NotNil(t, branded.Banner)
	assert.Equal(t, "avatar-key", branded.Avatar.Key)
	assert.Equal(t, "banner-key", branded.Banner.Key)
	assert.False(t, branded.Avatar.Version.IsZero())

	profile, err := f.store.GetProfile(ctx, ada.ID)
	require.NoError(t, err)
	require.NotNil(t, profile.Avatar, "a profile shows its channel's avatar")
	assert.Equal(t, "avatar-key", profile.Avatar.Key)

	updates := userstest.Only[userscontract.UsersChannelUpdated](t,
		userstest.Events(t, f.db), userscontract.SubjectChannelUpdated)
	require.Len(t, updates, 1)
	assert.Equal(t, []userscontract.ChannelField{
		userscontract.ChannelField_CHANNEL_FIELD_AVATAR,
		userscontract.ChannelField_CHANNEL_FIELD_BANNER,
	}, updates[0].GetChangedFields())

	_, err = f.store.ReplaceBranding(ctx, uuid.NewV7(), ptr("a"), ptr("b"))
	require.ErrorIs(t, err, models.ErrNotFound)
}

func TestReplaceBrandingOneImage(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ada := f.register(t, "ada", nil)
	c, err := f.store.CreateChannel(ctx, ada.ID, models.NewChannel{Handle: "@ada", Title: "Ada"})
	require.NoError(t, err)

	// The first image a channel sets leaves the other unset.
	avatarOnly, err := f.store.ReplaceBranding(ctx, c.ID, ptr("avatar-key"), nil)
	require.NoError(t, err)
	require.NotNil(t, avatarOnly.Avatar)
	assert.Equal(t, "avatar-key", avatarOnly.Avatar.Key)
	assert.Nil(t, avatarOnly.Banner, "no banner until one is set")

	// A later banner keeps the avatar.
	both, err := f.store.ReplaceBranding(ctx, c.ID, nil, ptr("banner-key"))
	require.NoError(t, err)
	require.NotNil(t, both.Avatar)
	require.NotNil(t, both.Banner)
	assert.Equal(t, "avatar-key", both.Avatar.Key, "an omitted image is kept")
	assert.Equal(t, "banner-key", both.Banner.Key)
	assert.False(t, both.Banner.Version.Before(avatarOnly.Avatar.Version))

	updates := userstest.Only[userscontract.UsersChannelUpdated](t,
		userstest.Events(t, f.db), userscontract.SubjectChannelUpdated)
	require.Len(t, updates, 2)
	assert.Equal(t, []userscontract.ChannelField{userscontract.ChannelField_CHANNEL_FIELD_AVATAR},
		updates[0].GetChangedFields(), "only the image replaced is news")
	assert.Equal(t, []userscontract.ChannelField{userscontract.ChannelField_CHANNEL_FIELD_BANNER},
		updates[1].GetChangedFields())

	// Naming neither image is a caller's mistake, refused before any write.
	_, err = f.store.ReplaceBranding(ctx, c.ID, nil, nil)
	require.Error(t, err)
	assert.Len(t, userstest.Only[userscontract.UsersChannelUpdated](t,
		userstest.Events(t, f.db), userscontract.SubjectChannelUpdated), 2,
		"nothing more was published")
}

// A write that fails rolls the replacement back, its event included.
func TestReplaceBrandingWriteFailures(t *testing.T) {
	sabotage := map[string]string{
		"update": `alter table users.channels rename column banner_key to banner_gone`,
		"event":  `alter table users.outbox rename to outbox_gone`,
	}

	for name, statement := range sabotage {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ada := f.register(t, "ada", nil)
			c, err := f.store.CreateChannel(t.Context(), ada.ID,
				models.NewChannel{Handle: "@ada", Title: "Ada"})
			require.NoError(t, err)
			f.db.MustExec(t, statement)

			_, err = f.store.ReplaceBranding(t.Context(), c.ID, ptr("avatar-key"), nil)
			require.Error(t, err)
			assert.NotErrorIs(t, err, models.ErrNotFound)

			var avatar sql.NullString
			require.NoError(t, f.db.QueryRowContext(t.Context(),
				`select avatar_key from users.channels where id = $1`, c.ID.String(),
			).Scan(&avatar))
			assert.False(t, avatar.Valid, "nothing was recorded")
		})
	}
}

// A closed database stands in for one that has gone away: every query fails
// with something other than a known domain error.
func TestStoreDatabaseFailures(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	id := uuid.NewV7()
	require.NoError(t, f.db.Close())

	failures := map[string]error{}
	_, failures["GetProfile"] = f.store.GetProfile(ctx, id)
	_, failures["UpdateProfile"] = f.store.UpdateProfile(ctx, id, models.ProfileUpdate{})
	_, failures["GetPreferences"] = f.store.GetPreferences(ctx, id)
	_, failures["ReplacePreferences"] = f.store.ReplacePreferences(ctx, id, models.Preferences{})
	_, failures["CreateChannel"] = f.store.CreateChannel(
		ctx,
		id,
		models.NewChannel{Handle: "@abc", Title: "t"},
	)
	_, failures["GetChannel"] = f.store.GetChannel(ctx, id)
	_, failures["GetChannels"] = f.store.GetChannels(ctx, []uuid.UUID{id})
	_, failures["RestrictedModes"] = f.store.RestrictedModes(ctx, []uuid.UUID{id}, false)
	_, failures["UpdateChannel"] = f.store.UpdateChannel(ctx, id, models.ChannelUpdate{})
	_, failures["ReplaceBranding"] = f.store.ReplaceBranding(ctx, id, ptr("a"), ptr("b"))
	failures["CheckHandle"] = f.store.CheckHandle(ctx, "@abc")

	for name, err := range failures {
		t.Run(name, func(t *testing.T) {
			require.Error(t, err)
			assert.False(t, errors.Is(err, models.ErrNotFound))
		})
	}

	// Nobody to ask about is answered without the database.
	none, err := f.store.RestrictedModes(ctx, nil, false)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestHandleHelpers(t *testing.T) {
	assert.Equal(t, "@ada", services.NormalizeHandle(" Ada "))
	assert.Equal(t, "@ada", services.NormalizeHandle("@ADA"))

	assert.True(t, services.ValidHandle("@ada_1"))
	assert.True(t, services.ValidHandle("@a.b"))
	assert.False(t, services.ValidHandle("@-.-"), "punctuation alone is no name")
	assert.False(t, services.ValidHandle("ada"), "the @ is part of a handle")
	assert.False(t, services.ValidHandle("@ab"), "too short")
	assert.False(t, services.ValidHandle("@"+string(make([]byte, 31))))
}
