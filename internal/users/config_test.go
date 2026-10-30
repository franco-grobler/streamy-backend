package users

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GetConfig reads ./config/users.yaml relative to the working directory, which
// is the repository root when the service runs.
func TestGetConfigReadsTheConfigFile(t *testing.T) {
	t.Setenv("STREAMY_USERS_DATABASE_HOST", "users-db.internal")
	t.Setenv("STREAMY_USERS_SERVER_PORT", "9091")
	t.Setenv("STREAMY_USERS_REGISTRATION_ORPHANGRACE", "2h")
	t.Chdir("../..")

	config := GetConfig()

	// Values from the file, durations decoded from their string form.
	assert.Equal(t, time.Minute, config.Cleanup.Interval)
	assert.Equal(t, 100, config.Cleanup.Batch)
	assert.Equal(t, 2160*time.Hour, config.Handles.ReleaseRetention)
	assert.Contains(t, config.Handles.Reserved, "@streamy")
	assert.Equal(t, "en", config.Preferences.Language)
	assert.Equal(t, "US", config.Preferences.Region)
	assert.True(t, config.Preferences.Autoplay)
	assert.False(t, config.Preferences.RestrictedMode)
	assert.Equal(t, 15*time.Minute, config.Branding.UploadTTL)

	// Values overridden by the environment.
	assert.Equal(t, 2*time.Hour, config.Registration.OrphanGrace)
	assert.Equal(t, "users-db.internal", config.Database.Host)

	require.Equal(t, ":9091", config.Address())
	assert.Contains(t, config.DSN(), "host=users-db.internal")
	assert.Contains(t, config.DSN(), "dbname=streamy_users")
	assert.Contains(t, config.DSN(), "sslmode=disable")
}
