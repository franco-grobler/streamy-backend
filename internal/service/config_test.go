package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadDerivesTheModulesDatabase(t *testing.T) {
	t.Chdir("../..")

	cfg, err := Load("users")

	require.NoError(t, err)
	assert.Equal(t, "streamy_users", cfg.Database.Name)
	assert.Contains(t, cfg.DSN(), "dbname=streamy_users")
	assert.Contains(t, cfg.DSN(), "binary_parameters=yes", "one round trip per query")
	assert.Equal(t, ":8080", cfg.Address())
	assert.Equal(t, ":9090", cfg.GRPCAddress())
	assert.Equal(t, time.Minute, cfg.GRPC.MaxConnectionAge)
	assert.Equal(t, 24*time.Hour, cfg.NATS.MaxAge)
	assert.Equal(t, "streamy-auth", cfg.Auth.Issuer)
	assert.Equal(t, "http://auth:8080/auth/.well-known/jwks.json", cfg.Auth.JWKSURL)
}

func TestLoadKeepsANamedDatabase(t *testing.T) {
	t.Setenv("STREAMY_SERVICE_DATABASE_NAME", "shared")
	t.Chdir("../..")

	cfg, err := Load("users")

	require.NoError(t, err)
	assert.Equal(t, "shared", cfg.Database.Name)
}

func TestLoadNamesEveryPeer(t *testing.T) {
	t.Setenv("STREAMY_SERVICE_PEERS_VIDEO", "dns:///streamy-video-grpc:9090")
	t.Chdir("../..")

	cfg, err := Load("feed")

	require.NoError(t, err)
	assert.Equal(t, "dns:///streamy-video-grpc:9090", cfg.Peers["video"])
	assert.Equal(t, "dns:///users:9090", cfg.Peers["users"])
	assert.Len(t, cfg.Peers, 13)
}

// The local backend serves files from one process's disk; another service
// could never read them.
func TestLoadRefusesLocalStorage(t *testing.T) {
	t.Setenv("STREAMY_SERVICE_STORAGE_BACKEND", "local")
	t.Chdir("../..")

	_, err := Load("video")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "s3")
}

func TestLoadRefusesAnUnknownModule(t *testing.T) {
	t.Chdir("../..")

	_, err := Load("billing")

	assert.Error(t, err)
}

func TestLoadOverridesFromTheEnvironment(t *testing.T) {
	t.Setenv("STREAMY_SERVICE_NATS_URL", "nats://nats.streamy:4222")
	t.Setenv("STREAMY_SERVICE_DATABASE_MAXOPENCONNS", "4")
	t.Setenv("STREAMY_SERVICE_GRPC_PORT", "9999")
	t.Setenv("STREAMY_SERVICE_NATS_MAXBYTES", "536870912")
	t.Chdir("../..")

	cfg, err := Load("search")

	require.NoError(t, err)
	assert.Equal(t, "nats://nats.streamy:4222", cfg.NATS.URL)
	assert.Equal(t, 4, cfg.Database.MaxOpenConns)
	assert.Equal(t, ":9999", cfg.GRPCAddress())
	assert.Equal(t, int64(536870912), cfg.NATS.MaxBytes)
}

// Every event handler holds a database connection for its transaction, so
// handlers running at once must leave connections for the requests the
// service is serving.
func TestHandlersLeaveConnectionsForRequests(t *testing.T) {
	t.Chdir("../..")

	cfg, err := Load("analytics")

	require.NoError(t, err)
	assert.Less(t, cfg.NATS.Workers, cfg.Database.MaxOpenConns)
	assert.LessOrEqual(t, len(Modules)*cfg.Database.MaxOpenConns+len(Modules), 200,
		"every pool plus each relay's listener fits the server's max_connections")
}
