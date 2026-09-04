package auth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GetConfig reads ./config/auth.yaml relative to the working directory, which
// is the repository root when the service runs.
func TestGetConfigReadsTheConfigFile(t *testing.T) {
	// The environment prefix is STREAMY_ plus the module name, and nested keys
	// are joined with underscores.
	t.Setenv("STREAMY_AUTH_DATABASE_HOST", "auth-db.internal")
	t.Setenv("STREAMY_AUTH_SERVER_PORT", "9090")
	t.Chdir("../..")

	config := GetConfig()

	// Values from the file.
	assert.Equal(t, "streamy-auth", config.Jwt.Issuer)
	assert.Equal(t, "config/auth/secrets", config.Jwt.Secrets.Directory)
	assert.Equal(t, uint16(300), config.Jwt.Lifetime.Access)
	assert.Equal(t, uint16(7200), config.Jwt.Lifetime.Refresh)
	assert.Equal(t, uint32(65536), config.Hasher.Memory)
	assert.Equal(t, uint8(2), config.Hasher.Parallelism)

	// Values overridden by the environment.
	assert.Equal(t, "auth-db.internal", config.Database.Host)
	assert.Equal(t, uint16(9090), config.Server.Port)

	require.Equal(t, ":9090", config.Address())
	assert.Contains(t, config.DSN(), "host=auth-db.internal")
	assert.Contains(t, config.DSN(), "dbname=streamy_auth")
	assert.Contains(t, config.DSN(), "sslmode=disable")
}
