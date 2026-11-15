package authn_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

// keyServer publishes a key set as auth's JWKS endpoint does, and can be
// told to change it or to fail.
type keyServer struct {
	*httptest.Server

	mu       sync.Mutex
	keys     []jwt.JSONWebKey
	failing  bool
	requests atomic.Int32
}

func newKeyServer(t *testing.T, keys ...*ecdsa.PrivateKey) *keyServer {
	t.Helper()

	s := &keyServer{}
	s.publish(t, keys...)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.requests.Add(1)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.failing {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": s.keys})
	}))
	t.Cleanup(s.Close)

	return s
}

func (s *keyServer) publish(t *testing.T, keys ...*ecdsa.PrivateKey) {
	t.Helper()

	set := make([]jwt.JSONWebKey, 0, len(keys))
	for _, k := range keys {
		jwk, err := jwt.NewJSONWebKey(&k.PublicKey)
		require.NoError(t, err)
		set = append(set, *jwk)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = set
}

func (s *keyServer) fail(failing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = failing
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	return k
}

const issuer = "streamy-auth"

func token(t *testing.T, key *ecdsa.PrivateKey, tokenType jwt.TokenType) string {
	t.Helper()

	claims := jwt.NewClaims("0190d8a6-7d1c-7cc3-8e0a-1a2b3c4d5e6f", issuer, nil,
		[]jwt.AuthenticationMethod{jwt.Password}, tokenType, time.Minute)
	signed, err := jwt.CreateToken(claims, key)
	require.NoError(t, err)

	return signed
}

func newJWKS(t *testing.T, s *keyServer, opts authn.JWKSOptions) *authn.JWKS {
	t.Helper()

	opts.URL = s.URL
	if opts.MinRefetch == 0 {
		opts.MinRefetch = time.Hour
	}

	return authn.NewJWKS(opts)
}

// run starts the periodic refresh and waits for the first fetch to finish.
func run(t *testing.T, j *authn.JWKS, s *keyServer) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = j.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(
		t,
		func() bool { return s.requests.Load() >= 1 },
		5*time.Second,
		time.Millisecond,
	)

	// A fetch that can succeed has landed before the test goes on.
	s.mu.Lock()
	servable := !s.failing && len(s.keys) > 0
	s.mu.Unlock()
	if servable {
		require.Eventually(t, j.Ready, 5*time.Second, time.Millisecond)
	}
}

func TestJWKSVerifiesATokenSignedByAPublishedKey(t *testing.T) {
	key := newKey(t)
	s := newKeyServer(t, key)
	j := newJWKS(t, s, authn.JWKSOptions{})
	run(t, j, s)

	claims, err := j.VerifyToken(token(t, key, jwt.Access))

	require.NoError(t, err)
	assert.Equal(t, issuer, claims.Issuer)
	assert.True(t, j.Ready())
}

func TestJWKSRefusesATokenFromAnUnpublishedKey(t *testing.T) {
	s := newKeyServer(t, newKey(t))
	j := newJWKS(t, s, authn.JWKSOptions{})
	run(t, j, s)

	_, err := j.VerifyToken(token(t, newKey(t), jwt.Access))

	assert.Error(t, err)
}

func TestJWKSRefusesATamperedToken(t *testing.T) {
	key := newKey(t)
	s := newKeyServer(t, key)
	j := newJWKS(t, s, authn.JWKSOptions{})
	run(t, j, s)

	signed := []byte(token(t, key, jwt.Access))
	signed[len(signed)-5] ^= 1

	_, err := j.VerifyToken(string(signed))

	assert.Error(t, err)
}

// A key auth rotates in must be honoured from the first token it signs, not
// from the next scheduled refresh.
func TestJWKSFetchesAgainForAKeyItDoesNotHold(t *testing.T) {
	old, rotated := newKey(t), newKey(t)
	s := newKeyServer(t, old)
	j := newJWKS(t, s, authn.JWKSOptions{MinRefetch: time.Millisecond})
	run(t, j, s)

	s.publish(t, old, rotated)
	time.Sleep(5 * time.Millisecond)

	_, err := j.VerifyToken(token(t, rotated, jwt.Access))

	require.NoError(t, err)
}

// A flood of tokens naming unknown keys must not become a flood of requests
// to auth.
func TestJWKSFetchesForUnknownKeysAtMostOncePerInterval(t *testing.T) {
	s := newKeyServer(t, newKey(t))
	j := newJWKS(t, s, authn.JWKSOptions{MinRefetch: time.Hour})
	run(t, j, s)
	before := s.requests.Load()

	for range 50 {
		_, err := j.VerifyToken(token(t, newKey(t), jwt.Access))
		require.Error(t, err)
	}

	assert.Equal(t, before, s.requests.Load())
}

func TestJWKSKeepsTheLastSetWhenAFetchFails(t *testing.T) {
	key := newKey(t)
	s := newKeyServer(t, key)
	j := newJWKS(t, s, authn.JWKSOptions{Refresh: 10 * time.Millisecond})
	run(t, j, s)

	s.fail(true)
	before := s.requests.Load()
	require.Eventually(t, func() bool { return s.requests.Load() >= before+2 },
		5*time.Second, time.Millisecond)

	_, err := j.VerifyToken(token(t, key, jwt.Access))

	require.NoError(t, err)
	assert.True(t, j.Ready())
}

// A service may start before auth does. It must start anyway, report not
// ready, and pick the keys up once auth answers.
func TestJWKSBecomesReadyOnceAuthAnswers(t *testing.T) {
	key := newKey(t)
	s := newKeyServer(t, key)
	s.fail(true)
	j := newJWKS(t, s, authn.JWKSOptions{Refresh: 10 * time.Millisecond})
	run(t, j, s)

	assert.False(t, j.Ready())
	_, err := j.VerifyToken(token(t, key, jwt.Access))
	require.Error(t, err)

	s.fail(false)

	require.Eventually(t, j.Ready, 5*time.Second, time.Millisecond)
	_, err = j.VerifyToken(token(t, key, jwt.Access))
	assert.NoError(t, err)
}

// Without keys the verifier cannot tell a good token from a bad one. The
// caller gets a 503 to retry, not a 401 that tells a client its token is
// bad and may sign the user out over auth's outage.
func TestAuthenticatorAnswers503WhileTheKeySetIsMissing(t *testing.T) {
	key := newKey(t)
	s := newKeyServer(t, key)
	s.fail(true)
	a := authn.New(newJWKS(t, s, authn.JWKSOptions{}), issuer)

	_, err := a.BearerAuth(t.Context(), nil, token(t, key, jwt.Access))

	var problem *apierr.Problem
	require.ErrorAs(t, err, &problem)
	assert.Equal(t, http.StatusServiceUnavailable, problem.Status)
	rec := httptest.NewRecorder()
	apierr.Middleware(apierr.Options{})(
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			apierr.Fail(r, err)
		}),
	).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
}

// A token signed by a key nobody published is still a 401 once the set is
// known to be current.
func TestAuthenticatorAnswers401ForAnUnpublishedKey(t *testing.T) {
	s := newKeyServer(t, newKey(t))
	j := newJWKS(t, s, authn.JWKSOptions{MinRefetch: time.Millisecond})
	run(t, j, s)
	a := authn.New(j, issuer)
	time.Sleep(5 * time.Millisecond)

	_, err := a.BearerAuth(t.Context(), nil, token(t, newKey(t), jwt.Access))

	var problem *apierr.Problem
	require.ErrorAs(t, err, &problem)
	assert.Equal(t, http.StatusUnauthorized, problem.Status)
}

// A request whose token names a key the set lacks must not wait behind a
// fetch that is already running; it is answered from the set in hand.
func TestAnUnknownKeyDoesNotWaitBehindAFetchInFlight(t *testing.T) {
	key := newKey(t)
	release := make(chan struct{})
	var slow atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if slow.Load() {
			<-release
		}
		jwk, _ := jwt.NewJSONWebKey(&key.PublicKey)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwk}})
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	j := authn.NewJWKS(
		authn.JWKSOptions{
			URL:        srv.URL,
			MinRefetch: time.Millisecond,
			Refresh:    50 * time.Millisecond,
		},
	)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = j.Run(ctx) }()
	require.Eventually(t, j.Ready, 5*time.Second, time.Millisecond)
	slow.Store(true)
	time.Sleep(100 * time.Millisecond) // the next refresh is now hanging

	start := time.Now()
	_, err := j.VerifyToken(token(t, newKey(t), jwt.Access))

	assert.Error(t, err)
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestJWKSRefusesASetWithNoUsableKey(t *testing.T) {
	s := newKeyServer(t)
	j := newJWKS(t, s, authn.JWKSOptions{})
	run(t, j, s)

	assert.False(t, j.Ready())
}

// A service that starts before auth must not wait a whole Refresh for its
// first key set: until it holds one, it retries soon.
func TestJWKSRetriesSoonUntilItHoldsAKeySet(t *testing.T) {
	key := newKey(t)
	s := newKeyServer(t, key)
	s.fail(true)
	j := newJWKS(t, s, authn.JWKSOptions{Refresh: time.Hour})
	run(t, j, s)

	s.fail(false)

	require.Eventually(t, j.Ready, 5*time.Second, 10*time.Millisecond)
}
