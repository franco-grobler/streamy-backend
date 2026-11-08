package services_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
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
)

func registration(name string) models.Registration {
	return models.Registration{
		Username: name, Password: "a long enough password",
		NewProfile: models.NewProfile{DisplayName: name},
	}
}

// failingProfile is a registration whose profile write the database refuses:
// the display name is longer than the column allows. Validation at the edge
// would stop it; the saga must cope anyway.
func failingProfile() models.Registration {
	return registration(strings.Repeat("x", 101))
}

type cleanupRow struct {
	reason    string
	attempts  int
	notBefore time.Time
	lastError sql.NullString
}

func cleanupFor(t *testing.T, f *fixture, id string) (cleanupRow, bool) {
	t.Helper()

	var row cleanupRow
	err := f.db.QueryRowContext(t.Context(), `
		select reason, attempts, not_before, last_error from users.credential_cleanups where auth_id = $1`, id,
	).Scan(&row.reason, &row.attempts, &row.notBefore, &row.lastError)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false
	}
	require.NoError(t, err)

	return row, true
}

func erased(t *testing.T, f *fixture, id string) bool {
	t.Helper()

	var n int
	require.NoError(t, f.db.QueryRowContext(t.Context(),
		`select count(*) from users.erased_accounts where auth_id = $1`, id).Scan(&n))

	return n == 1
}

func TestRegisterCreatesTheProfileAndPublishes(t *testing.T) {
	f := newFixture(t)

	reg := registration("ada")
	reg.Country = ptr("GB")
	p, err := f.accounts.Register(t.Context(), reg)
	require.NoError(t, err)

	assert.Equal(
		t,
		f.auth.Created["ada"],
		p.ID.String(),
		"the profile keys on the credential's public UUID",
	)
	assert.Equal(t, "ada", p.DisplayName)
	assert.Empty(t, f.auth.DeletedIDs(), "nothing to compensate")

	created := userstest.Only[userscontract.UsersProfileCreated](t,
		userstest.Events(t, f.db), userscontract.SubjectProfileCreated)
	require.Len(t, created, 1)
	assert.Equal(t, p.ID.String(), created[0].GetUserId())
	assert.Equal(t, "GB", created[0].GetCountry())
}

func TestRegisterUsernameTaken(t *testing.T) {
	f := newFixture(t)
	f.register(t, "ada", nil)

	_, err := f.accounts.Register(t.Context(), registration("ada"))
	require.ErrorIs(t, err, models.ErrUsernameTaken)
	assert.Len(t, userstest.Events(t, f.db), 1, "only the first registration published")
}

func TestRegisterCredentialFailureWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.auth.CreateErr = userstest.Unavailable

	_, err := f.accounts.Register(t.Context(), registration("ada"))
	require.ErrorIs(t, err, models.ErrCredentialUnavailable)
	assert.Empty(t, userstest.Events(t, f.db))
	assert.Empty(t, f.auth.DeletedIDs())
}

func TestRegisterMalformedCredential(t *testing.T) {
	f := newFixture(t)
	f.auth.UserID = "not-a-uuid"

	_, err := f.accounts.Register(t.Context(), registration("ada"))
	require.ErrorIs(t, err, models.ErrCredentialUnavailable)
	assert.Empty(t, userstest.Events(t, f.db))
}

func TestRegisterCompensatesAFailedProfileWrite(t *testing.T) {
	f := newFixture(t)

	_, err := f.accounts.Register(t.Context(), failingProfile())
	require.ErrorIs(t, err, models.ErrRegistrationCompensated)

	id := f.auth.Created[failingProfile().Username]
	assert.Equal(t, []string{id}, f.auth.DeletedIDs(), "the credential is deleted again")
	assert.Empty(t, userstest.Events(t, f.db), "the outbox row rolled back with the profile")

	_, queued := cleanupFor(t, f, id)
	assert.False(t, queued, "a successful compensation leaves nothing to sweep")
}

func TestRegisterCompensationSurvivesACancelledRequest(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := f.accounts.Register(ctx, registration("ada"))
	require.ErrorIs(t, err, models.ErrRegistrationCompensated,
		"the profile write fails with the request, and the compensation still runs")
	assert.Equal(t, []string{f.auth.Created["ada"]}, f.auth.DeletedIDs())
}

func TestRegisterCompensationFailureQueuesTheOrphan(t *testing.T) {
	f := newFixture(t)
	f.auth.DeleteErrs = []error{userstest.Unavailable}

	_, err := f.accounts.Register(t.Context(), failingProfile())
	require.ErrorIs(t, err, models.ErrRegistrationIncomplete)

	id := f.auth.Created[failingProfile().Username]
	row, queued := cleanupFor(t, f, id)
	require.True(t, queued, "the credential is queued for the sweep")
	assert.Equal(t, "registration", row.reason)
	assert.WithinDuration(t, time.Now().Add(time.Hour), row.notBefore, time.Minute,
		"after the grace period, so the owner can reconnect first")
	assert.Contains(t, row.lastError.String, "unavailable")

	// Not due yet: the sweep leaves it alone.
	done, err := f.accounts.Sweep(t.Context(), 10)
	require.NoError(t, err)
	assert.Zero(t, done)
	assert.Empty(t, f.auth.DeletedIDs())
}

func TestRegisterCompensationFailureWithTheDatabaseGone(t *testing.T) {
	f := newFixture(t)
	f.auth.DeleteErrs = []error{userstest.Unavailable}
	require.NoError(t, f.db.Close())

	// The profile write and the queueing both fail; the error still says
	// the credential was left behind, so the caller can reconnect.
	_, err := f.accounts.Register(t.Context(), registration("ada"))
	require.ErrorIs(t, err, models.ErrRegistrationIncomplete)
}

func TestReconnectRecoversAnOrphanedCredential(t *testing.T) {
	f := newFixture(t)
	f.auth.DeleteErrs = []error{userstest.Unavailable}

	_, err := f.accounts.Register(t.Context(), registration(strings.Repeat("y", 101)))
	require.ErrorIs(t, err, models.ErrRegistrationIncomplete)
	id := uuid.MustParse(f.auth.Created[strings.Repeat("y", 101)])

	// The owner signs in with the orphaned credential and retries.
	p, err := f.accounts.Reconnect(
		t.Context(),
		id,
		models.NewProfile{DisplayName: "Ada", Country: ptr("GB")},
	)
	require.NoError(t, err)
	assert.Equal(t, id, p.ID)
	assert.Equal(t, "GB", *p.Country)

	_, queued := cleanupFor(t, f, id.String())
	assert.False(t, queued, "the credential is no longer an orphan")

	created := userstest.Only[userscontract.UsersProfileCreated](t,
		userstest.Events(t, f.db), userscontract.SubjectProfileCreated)
	require.Len(t, created, 1)
	assert.Equal(t, id.String(), created[0].GetUserId())

	_, err = f.accounts.Reconnect(t.Context(), id, models.NewProfile{DisplayName: "Ada"})
	require.ErrorIs(t, err, models.ErrProfileExists, "a second reconnection is refused")
}

func TestReconnectRefusesADeletedAccount(t *testing.T) {
	f := newFixture(t)
	p := f.register(t, "ada", nil)
	require.NoError(t, f.accounts.Delete(t.Context(), p.ID))

	// The deleted user's access token is still valid until it expires.
	_, err := f.accounts.Reconnect(t.Context(), p.ID, models.NewProfile{DisplayName: "Ada"})
	require.ErrorIs(t, err, models.ErrAccountErased)
}

func TestReconnectWithTheDatabaseGone(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.db.Close())

	_, err := f.accounts.Reconnect(t.Context(), uuid.NewV7(), models.NewProfile{DisplayName: "Ada"})
	require.Error(t, err)
	assert.False(t, errors.Is(err, models.ErrProfileExists))
}

func TestDeleteErasesTheAccount(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	p := f.register(t, "ada", nil)
	c, err := f.store.CreateChannel(ctx, p.ID, models.NewChannel{Handle: "@ada", Title: "Ada"})
	require.NoError(t, err)
	_, err = f.store.ReplaceBranding(ctx, c.ID, ptr("images/a.jpg"), ptr("images/b.jpg"))
	require.NoError(t, err)
	_, err = f.store.ReplacePreferences(ctx, p.ID, models.Preferences{Language: "en", Region: "GB"})
	require.NoError(t, err)

	require.NoError(t, f.accounts.Delete(ctx, p.ID))

	_, err = f.store.GetProfile(ctx, p.ID)
	require.ErrorIs(t, err, models.ErrNotFound)
	_, err = f.store.GetChannel(ctx, c.ID)
	require.ErrorIs(t, err, models.ErrNotFound, "the channel cascades")
	prefs, err := f.store.GetPreferences(ctx, p.ID)
	require.NoError(t, err)
	assert.Nil(t, prefs, "preferences cascade")

	assert.Equal(t, []string{p.ID.String()}, f.auth.DeletedIDs(), "the credential is deleted")
	assert.ElementsMatch(t, []string{"images/a.jpg", "images/b.jpg"}, f.images.deleted)
	assert.True(t, erased(t, f, p.ID.String()))

	deleted := userstest.Only[userscontract.UsersProfileDeleted](t,
		userstest.Events(t, f.db), userscontract.SubjectProfileDeleted)
	require.Len(t, deleted, 1)
	assert.Equal(t, p.ID.String(), deleted[0].GetUserId())
	assert.Equal(t, []string{c.ID.String()}, deleted[0].GetChannelIds(),
		"the channels travel with the event, since nobody is left to ask")
}

func TestDeleteConvergesWithoutAProfile(t *testing.T) {
	f := newFixture(t)
	id := uuid.NewV7()

	require.NoError(t, f.accounts.Delete(t.Context(), id))
	assert.Equal(t, []string{id.String()}, f.auth.DeletedIDs())

	deleted := userstest.Only[userscontract.UsersProfileDeleted](t,
		userstest.Events(t, f.db), userscontract.SubjectProfileDeleted)
	require.Len(t, deleted, 1)
	assert.Empty(t, deleted[0].GetChannelIds())
}

func TestDeleteQueuesACredentialAuthRefused(t *testing.T) {
	f := newFixture(t)
	p := f.register(t, "ada", nil)
	f.auth.DeleteErrs = []error{userstest.Unavailable}
	f.images.err = errors.New("store down")

	require.NoError(t, f.accounts.Delete(t.Context(), p.ID), "the deletion is accepted either way")

	row, queued := cleanupFor(t, f, p.ID.String())
	require.True(t, queued)
	assert.Equal(t, "deletion", row.reason)
	assert.WithinDuration(t, time.Now(), row.notBefore, time.Minute, "due at once")

	// The sweep finishes it.
	done, err := f.accounts.Sweep(t.Context(), 0)
	require.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, []string{p.ID.String()}, f.auth.DeletedIDs())

	_, queued = cleanupFor(t, f, p.ID.String())
	assert.False(t, queued)
}

func TestDeleteWithTheDatabaseGone(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.db.Close())

	require.Error(t, f.accounts.Delete(t.Context(), uuid.NewV7()))
	assert.Empty(t, f.auth.DeletedIDs(), "the profile goes first, so auth is not called")
}

func TestDeleteQueueingFailureIsLogged(t *testing.T) {
	f := newFixture(t)
	p := f.register(t, "ada", nil)
	f.auth.DeleteErrs = []error{userstest.Unavailable}
	f.db.MustExec(t, `alter table users.credential_cleanups rename to credential_cleanups_gone`)

	require.NoError(t, f.accounts.Delete(t.Context(), p.ID))
	assert.Empty(t, f.auth.DeletedIDs())
}

func TestSweepDeletesAnOrphanAfterItsGrace(t *testing.T) {
	f := newFixture(t)
	f.auth.DeleteErrs = []error{userstest.Unavailable}
	_, err := f.accounts.Register(t.Context(), failingProfile())
	require.ErrorIs(t, err, models.ErrRegistrationIncomplete)
	id := f.auth.Created[failingProfile().Username]

	f.db.MustExec(
		t,
		`update users.credential_cleanups set not_before = now() - interval '1 second'`,
	)

	done, err := f.accounts.Sweep(t.Context(), 10)
	require.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, []string{id}, f.auth.DeletedIDs())
	assert.True(t, erased(t, f, id), "a later reconnection with a lingering token is refused")

	_, err = f.accounts.Reconnect(
		t.Context(),
		uuid.MustParse(id),
		models.NewProfile{DisplayName: "x"},
	)
	require.ErrorIs(t, err, models.ErrAccountErased)
}

func TestSweepDropsAReconnectedOrphan(t *testing.T) {
	f := newFixture(t)
	p := f.register(t, "ada", nil)

	// As if a compensation had failed and the owner then reconnected without
	// the cleanup row being dropped, e.g. by an older replica.
	f.db.MustExec(t, `insert into users.credential_cleanups (auth_id, reason, not_before)
		values ('`+p.ID.String()+`', 'registration', now() - interval '1 second')`)

	done, err := f.accounts.Sweep(t.Context(), 10)
	require.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Empty(t, f.auth.DeletedIDs(), "a credential with a profile is kept")
	assert.False(t, erased(t, f, p.ID.String()))

	_, queued := cleanupFor(t, f, p.ID.String())
	assert.False(t, queued)
}

func TestSweepBacksOffWhenAuthStillRefuses(t *testing.T) {
	f := newFixture(t)
	id := uuid.NewV7().String()
	f.db.MustExec(t, `insert into users.credential_cleanups (auth_id, reason, not_before, attempts)
		values ('`+id+`', 'deletion', now() - interval '1 second', 3)`)
	f.auth.DeleteErrs = []error{userstest.Unavailable}

	done, err := f.accounts.Sweep(t.Context(), 10)
	require.NoError(t, err)
	assert.Zero(t, done)

	row, queued := cleanupFor(t, f, id)
	require.True(t, queued)
	assert.Equal(t, 4, row.attempts)
	assert.WithinDuration(t, time.Now().Add(8*time.Minute), row.notBefore, time.Minute,
		"the interval doubled per attempt")
	assert.Contains(t, row.lastError.String, "unavailable")

	// The backoff is capped.
	f.db.MustExec(t, `update users.credential_cleanups set attempts = 40, not_before = now()`)
	f.auth.DeleteErrs = []error{userstest.Unavailable}
	_, err = f.accounts.Sweep(t.Context(), 10)
	require.NoError(t, err)
	row, _ = cleanupFor(t, f, id)
	assert.WithinDuration(t, time.Now().Add(time.Hour), row.notBefore, time.Minute)
}

func TestSweepWithTheDatabaseGone(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.db.Close())

	_, err := f.accounts.Sweep(t.Context(), 10)
	require.Error(t, err)
}

func TestSweepStopsWhenTheDatabaseFailsMidway(t *testing.T) {
	f := newFixture(t)
	id := uuid.NewV7().String()
	f.db.MustExec(t, `insert into users.credential_cleanups (auth_id, reason, not_before)
		values ('`+id+`', 'registration', now() - interval '1 second')`)
	// The account lock still works, but the tombstone cannot be written.
	f.db.MustExec(t, `alter table users.erased_accounts rename to erased_accounts_gone`)

	_, err := f.accounts.Sweep(t.Context(), 10)
	require.Error(t, err)
	assert.Empty(t, f.auth.DeletedIDs(), "nothing is deleted without the tombstone")
}

func TestSweepRecordingFailure(t *testing.T) {
	f := newFixture(t)
	id := uuid.NewV7().String()
	f.db.MustExec(t, `insert into users.credential_cleanups (auth_id, reason, not_before)
		values ('`+id+`', 'deletion', now() - interval '1 second')`)
	// Reads succeed; the update of the attempt does not.
	f.db.MustExec(
		t,
		`alter table users.credential_cleanups add constraint no_retries check (attempts = 0)`,
	)
	f.auth.DeleteErrs = []error{userstest.Unavailable}

	_, err := f.accounts.Sweep(t.Context(), 10)
	require.Error(t, err)
}

func TestSweepDropFailure(t *testing.T) {
	f := newFixture(t)
	id := uuid.NewV7().String()
	f.db.MustExec(t, `insert into users.credential_cleanups (auth_id, reason, not_before)
		values ('`+id+`', 'deletion', now() - interval '1 second');
		create function users.keep() returns trigger language plpgsql as
			$$ begin raise exception 'kept'; end $$;
		create trigger keep before delete on users.credential_cleanups
			for each row execute function users.keep();`)

	_, err := f.accounts.Sweep(t.Context(), 10)
	require.Error(t, err)
	assert.Equal(
		t,
		[]string{id},
		f.auth.DeletedIDs(),
		"the credential went; the row stays for a retry",
	)
}

func TestNewAccountsDefaults(t *testing.T) {
	db := userstest.NewDB(t)
	ob, err := outbox.New("users")
	require.NoError(t, err)
	auth := &userstest.Auth{DeleteErrs: []error{userstest.Unavailable}}

	accounts := services.NewAccounts(db.DB, ob, auth, &fakeImages{}, services.AccountsOptions{})

	_, err = accounts.Register(t.Context(), failingProfile())
	require.ErrorIs(t, err, models.ErrRegistrationIncomplete)

	var notBefore time.Time
	require.NoError(t, db.QueryRowContext(t.Context(),
		`select not_before from users.credential_cleanups`).Scan(&notBefore))
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), notBefore, time.Minute,
		"a day's grace by default")
}
