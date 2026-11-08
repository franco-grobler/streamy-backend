package services_test

import (
	"context"
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/services"
	authmigrations "github.com/franco-grobler/streamy-backend/migrations/auth"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// openTestDB returns a fresh database with auth's migrations applied,
// skipping the test when no integration server is configured; see pgtest.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()

	db := pgtest.New(t)
	_, err := migrate.Apply(
		t.Context(),
		db.DB,
		migrate.Module{Schema: "auth", FS: authmigrations.FS()},
	)
	require.NoError(t, err)

	return db.DB
}

// newIntegrationUserService returns a service backed by the real database.
// The hashing parameters are the cheapest the algorithm accepts, since these
// tests exercise the queries rather than the hash.
func newIntegrationUserService(t *testing.T) *services.UserService {
	t.Helper()

	ob, err := outbox.New("auth")
	require.NoError(t, err)

	return services.NewUserService(openTestDB(t), hashers.NewArgon2ID(8, 1, 1, 8, 16), ob)
}

// outboxEvents returns the account deletions waiting in auth.outbox, by the
// user each names.
func outboxEvents(t *testing.T, service *services.UserService) []string {
	t.Helper()

	rows, err := service.DB.QueryContext(t.Context(),
		`select subject, payload from auth.outbox order by id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var users []string
	for rows.Next() {
		msg := bus.Message{}
		require.NoError(t, rows.Scan(&msg.Subject, &msg.Data))
		require.Equal(t, authcontract.SubjectAccountDeleted, msg.Subject)

		event, err := bus.Decode[authcontract.AuthAccountDeleted](msg)
		require.NoError(t, err)
		users = append(users, event.GetUserId())
	}
	require.NoError(t, rows.Err())

	return users
}

// uniqueUsername names a user for one test. Each test has a database of its
// own, so nothing needs removing afterwards.
func uniqueUsername(t *testing.T, _ *services.UserService) string {
	t.Helper()
	return "test-" + uuid.New().String()
}

// uuidVersion reports a UUID's version, which RFC 9562 stores in the high half
// of byte 6. The standard library exposes no accessor for it.
func uuidVersion(id uuid.UUID) int {
	return int(id[6] >> 4)
}

func TestUserServiceRoundTrip(t *testing.T) {
	service := newIntegrationUserService(t)
	username := uniqueUsername(t, service)

	created, err := service.CreateUser(username, "a long enough password")
	require.NoError(t, err)
	require.NotNil(t, created)

	assert.NotEqual(t, uuid.Nil(), created.ID)
	assert.NotEqual(t, uuid.Nil(), created.UUID)
	assert.Equal(t, 7, uuidVersion(created.ID), "the primary key must be a UUIDv7")
	assert.Equal(t, 7, uuidVersion(created.UUID), "the public id must be a UUIDv7")
	assert.Equal(t, username, created.Username)
	assert.NotEmpty(t, created.PasswordHash)
	assert.NotContains(t, created.PasswordHash, "a long enough password")
	assert.False(t, created.CreatedAt.IsZero(), "the database must stamp created_at")
	assert.False(t, created.LastLogin.IsZero(), "the database must stamp last_login")

	byUsername, err := service.GetUserByUsername(username)
	require.NoError(t, err)
	assert.Equal(t, created.UUID, byUsername.UUID)
	assert.Equal(t, created.ID, byUsername.ID, "the primary key must be read back")

	byUUID, err := service.GetUserByUUID(created.UUID)
	require.NoError(t, err)
	assert.Equal(t, username, byUUID.Username)

	assert.True(t, service.ComparePassword(byUsername, "a long enough password"))
	assert.False(t, service.ComparePassword(byUsername, "the wrong password"))
}

func TestUserServiceReportsMissingUsers(t *testing.T) {
	service := newIntegrationUserService(t)

	_, err := service.GetUserByUsername("nobody-" + uuid.New().String())
	assert.ErrorIs(t, err, sql.ErrNoRows, "the API relies on this to answer 401")

	_, err = service.GetUserByUUID(uuid.NewV7())
	assert.ErrorIs(t, err, sql.ErrNoRows)
}

func TestUserServiceUpdatePassword(t *testing.T) {
	service := newIntegrationUserService(t)
	username := uniqueUsername(t, service)

	created, err := service.CreateUser(username, "the first password")
	require.NoError(t, err)

	require.NoError(t, service.UpdatePassword(created.UUID, "the second password"))

	updated, err := service.GetUserByUsername(username)
	require.NoError(t, err)
	assert.False(t, service.ComparePassword(updated, "the first password"))
	assert.True(t, service.ComparePassword(updated, "the second password"))
}

func TestUserServiceRecordLogin(t *testing.T) {
	service := newIntegrationUserService(t)
	username := uniqueUsername(t, service)

	created, err := service.CreateUser(username, "a long enough password")
	require.NoError(t, err)

	require.NoError(t, service.RecordLogin(created.UUID))

	updated, err := service.GetUserByUUID(created.UUID)
	require.NoError(t, err)
	assert.True(
		t,
		updated.LastLogin.After(created.LastLogin),
		"recording a login must move last_login forward",
	)
}

// A nil user must still be comparable, which is what keeps an unknown username
// indistinguishable from a wrong password.
func TestUserServiceComparePasswordWithNilUser(t *testing.T) {
	service := newIntegrationUserService(t)
	assert.False(t, service.ComparePassword(nil, "any password"))
}

func TestUserServiceDeleteUser(t *testing.T) {
	service := newIntegrationUserService(t)
	username := uniqueUsername(t, service)

	created, err := service.CreateUser(username, "a long enough password")
	require.NoError(t, err)

	require.NoError(t, service.DeleteUser(created.UUID))
	_, err = service.GetUserByUsername(username)
	require.Error(t, err, "the credential is gone")

	require.NoError(t, service.DeleteUser(created.UUID), "deleting twice converges")

	_, err = service.CreateUser(username, "a long enough password")
	require.NoError(t, err, "the username is free to claim again")
}

func TestUserServiceDeleteAccount(t *testing.T) {
	service := newIntegrationUserService(t)
	username := uniqueUsername(t, service)

	created, err := service.CreateUser(username, "a long enough password")
	require.NoError(t, err)

	require.NoError(t, service.DeleteAccount(t.Context(), created.UUID))

	// Disabled at once: it can neither sign in nor refresh.
	_, err = service.GetUserByUsername(username)
	require.ErrorIs(t, err, sql.ErrNoRows, "a deleted account cannot sign in")
	_, err = service.GetUserByUUID(created.UUID)
	require.ErrorIs(t, err, sql.ErrNoRows, "nor refresh its tokens")
	assert.Equal(t, []string{created.UUID.String()}, outboxEvents(t, service),
		"published in the same transaction")

	require.NoError(t, service.DeleteAccount(t.Context(), created.UUID))
	assert.Len(t, outboxEvents(t, service), 1, "deleting twice publishes once")

	// The row waits for users to erase the profile; until DeleteUser removes
	// it, the username stays taken.
	_, err = service.CreateUser(username, "a long enough password")
	require.Error(t, err, "the disabled row still holds the username")

	require.NoError(t, service.DeleteUser(created.UUID))
	_, err = service.CreateUser(username, "a long enough password")
	require.NoError(t, err, "the username is free once the row is removed")

	require.NoError(t, service.DeleteAccount(t.Context(), uuid.NewV7()),
		"an unknown account is nothing to delete")
	assert.Len(t, outboxEvents(t, service), 1)
}

// The event is committed with the change, so a crash before the relay runs
// delays it and loses nothing: a relay started afterwards publishes it.
func TestUserServiceDeleteAccountSurvivesACrashBeforeThePublish(t *testing.T) {
	service := newIntegrationUserService(t)

	created, err := service.CreateUser(uniqueUsername(t, service), "a long enough password")
	require.NoError(t, err)
	require.NoError(t, service.DeleteAccount(t.Context(), created.UUID))

	// No relay ran: the process died here, and the event waits.
	require.Len(t, outboxEvents(t, service), 1)

	memory := bus.NewMemory(bus.MemoryOptions{})
	t.Cleanup(func() { _ = memory.Close(context.Background()) })

	received := make(chan string, 1)
	require.NoError(t, memory.Subscribe(authcontract.SubjectAccountDeleted, "test",
		bus.On(func(_ context.Context, _ bus.Message, e *authcontract.AuthAccountDeleted) error {
			received <- e.GetUserId()
			return nil
		})))

	require.NoError(t, service.Outbox.Relay(service.DB, memory, outbox.RelayOptions{}).
		Drain(t.Context()))

	select {
	case id := <-received:
		assert.Equal(t, created.UUID.String(), id)
	case <-time.After(10 * time.Second):
		t.Fatal("the event was never published")
	}
	assert.Empty(t, outboxEvents(t, service), "a published event leaves the outbox")
}

// The credential is disabled only with its event: without the event users
// would never erase the profile, so an outbox that refuses it rolls the
// disabling back.
func TestUserServiceDeleteAccountIsAtomic(t *testing.T) {
	service := newIntegrationUserService(t)

	created, err := service.CreateUser(uniqueUsername(t, service), "a long enough password")
	require.NoError(t, err)

	_, err = service.DB.ExecContext(t.Context(), `drop table auth.outbox`)
	require.NoError(t, err)

	require.Error(t, service.DeleteAccount(t.Context(), created.UUID))
	_, err = service.GetUserByUUID(created.UUID)
	require.NoError(t, err, "the credential still signs in, to be deleted again")
}

func TestUserServiceDeleteAccountWhenTheUpdateFails(t *testing.T) {
	service := newIntegrationUserService(t)

	_, err := service.DB.ExecContext(t.Context(), `drop table auth.users`)
	require.NoError(t, err)

	require.Error(t, service.DeleteAccount(t.Context(), uuid.NewV7()))
}

func TestUserServiceDeleteAccountWithTheDatabaseGone(t *testing.T) {
	service := newIntegrationUserService(t)
	require.NoError(t, service.DB.Close())

	require.Error(t, service.DeleteAccount(t.Context(), uuid.NewV7()))
}
