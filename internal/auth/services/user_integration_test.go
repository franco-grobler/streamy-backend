package services_test

import (
	"database/sql"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/services"
	authmigrations "github.com/franco-grobler/streamy-backend/migrations/auth"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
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
	return services.NewUserService(openTestDB(t), hashers.NewArgon2ID(8, 1, 1, 8, 16))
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
