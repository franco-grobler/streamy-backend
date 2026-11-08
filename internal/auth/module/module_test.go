package module

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	"github.com/franco-grobler/streamy-backend/internal/auth/api"
	keyreplacer "github.com/franco-grobler/streamy-backend/internal/key-replacer"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	"github.com/franco-grobler/streamy-backend/pkg/fs"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

// post sends body as JSON to the module's routes, with token when one is
// given, and returns the status.
func post(t *testing.T, mux http.Handler, path, token string, body any) int {
	t.Helper()

	data, err := json.Marshal(body)
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path,
		bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	return rec.Code
}

// An account deleted through the HTTP API can no longer sign in, and the
// event users erases it on reaches the bus through the module's relay.
func TestAccountDeletionPublishesThroughTheRelay(t *testing.T) {
	keys := t.TempDir()
	require.NoError(t, keyreplacer.WritePrivateKey(fs.NewLocal(), keys))
	t.Setenv("STREAMY_AUTH_JWT_SECRETS_DIRECTORY", keys)
	// The signing keys are found through the configuration, which is read
	// from the repository root.
	t.Chdir("../../..")

	db := pgtest.New(t)
	_, err := migrate.Apply(t.Context(), db.DB, Migrations())
	require.NoError(t, err)

	memory := bus.NewMemory(bus.MemoryOptions{})
	t.Cleanup(func() { _ = memory.Close(context.Background()) })

	var config auth.Config
	config.Jwt.Issuer = auth.GetConfig().Jwt.Issuer
	// The cheapest parameters Argon2id accepts: this exercises the flow,
	// not the hash.
	config.Hasher.Memory, config.Hasher.Iterations, config.Hasher.Parallelism = 8, 1, 1
	config.Hasher.SaltLength, config.Hasher.KeyLength = 8, 16

	m, err := New(config, platform.Deps{DB: db.DB, DSN: db.DSN, Bus: memory})
	require.NoError(t, err)
	assert.Equal(t, "auth", m.Name())
	require.NoError(t, m.Subscribe(), "auth consumes nothing")

	routes := http.NewServeMux()
	m.Register(routes)
	// The binary installs the error middleware around every module's routes.
	mux := apierr.Middleware(api.DefaultErrorOptions())(routes)

	received := make(chan string, 1)
	require.NoError(t, memory.Subscribe(authcontract.SubjectAccountDeleted, "test",
		bus.On(func(_ context.Context, _ bus.Message, e *authcontract.AuthAccountDeleted) error {
			received <- e.GetUserId()
			return nil
		})))

	const password = "a long enough password"
	created, err := m.Port().CreateCredential(t.Context(),
		&authcontract.CreateCredentialRequest{Username: "ada", Password: password})
	require.NoError(t, err)
	access, _, err := m.Verifier().CreateTokenPair(created.GetUserId(),
		[]string{config.Jwt.Issuer}, []jwt.AuthenticationMethod{jwt.Password})
	require.NoError(t, err)

	assert.Equal(t, http.StatusForbidden,
		post(t, mux, "/auth/account/deletion", access, map[string]any{"password": "wrong"}))
	assert.Equal(t, http.StatusAccepted,
		post(t, mux, "/auth/account/deletion", access, map[string]any{"password": password}))
	assert.Equal(t, http.StatusUnauthorized,
		post(t, mux, "/auth/token", "", map[string]any{"username": "ada", "password": password}),
		"a deleted account cannot sign in")

	// Committed before the relay runs, as after a crash: it is published
	// once the relay starts.
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	select {
	case id := <-received:
		assert.Equal(t, created.GetUserId(), id)
	case <-time.After(10 * time.Second):
		t.Fatal("streamy.auth.account.deleted was never published")
	}

	cancel()
	require.NoError(t, <-done)
}
