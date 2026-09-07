package services_test

import (
	"database/sql"
	"os"
	"testing"
	"uuid"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/services"
)

// testDatabaseEnv names the connection string for the integration database.
// Without it these tests skip, so the default `go test ./...` needs no
// database.
//
//	STREAMY_TEST_DATABASE_DSN="postgres://streamy:streamy@localhost:15432/streamy_auth?sslmode=disable" \
//	    go test ./internal/auth/services/...
const testDatabaseEnv = "STREAMY_TEST_DATABASE_DSN"

// openTestDB connects to the integration database, skipping the test when none
// is configured.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv(testDatabaseEnv)
	if dsn == "" {
		t.Skipf("set %s to run the database integration tests", testDatabaseEnv)
	}

	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	require.NoError(t, db.Ping(), "the migrations must have been applied")

	t.Cleanup(func() { _ = db.Close() })

	return db
}

// newIntegrationUserService returns a service backed by the real database.
// The hashing parameters are the cheapest the algorithm accepts, since these
// tests exercise the queries rather than the hash.
func newIntegrationUserService(t *testing.T) *services.UserService {
	t.Helper()
	return services.NewUserService(openTestDB(t), hashers.NewArgon2ID(8, 1, 1, 8, 16))
}

// uniqueUsername keeps repeated runs from colliding on the unique constraint,
// and removes the row afterwards.
func uniqueUsername(t *testing.T, service *services.UserService) string {
	t.Helper()

	username := "test-" + uuid.New().String()
	t.Cleanup(func() {
		user, err := service.GetUserByUsername(username)
		if err != nil {
			return
		}
		_, _ = openTestDB(t).Exec("DELETE FROM auth.users WHERE uuid = $1", user.UUID.String())
	})

	return username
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
