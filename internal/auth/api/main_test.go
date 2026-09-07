package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/models"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

const testPassword = "correct horse battery staple"

// stubUserService serves users from memory, standing in for the database.
type stubUserService struct {
	users        map[string]*models.User
	hasher       hashers.Hasher
	dummyHash    string
	recordedLogs []uuid.UUID
	compareCalls int
}

func newStubUserService(t *testing.T) *stubUserService {
	t.Helper()

	// Argon2id at its production cost makes the tests needlessly slow, so the
	// parameters are dialled down to the minimum the algorithm accepts.
	hasher := hashers.NewArgon2ID(8, 1, 1, 8, 16)
	hash, err := hasher.CreateHash(testPassword)
	require.NoError(t, err)

	user := &models.User{
		ID:           uuid.NewV7(),
		UUID:         uuid.NewV7(),
		Username:     "ada",
		PasswordHash: hash,
	}

	dummyHash, err := hasher.CreateHash("nobody can supply this")
	require.NoError(t, err)

	return &stubUserService{
		users:     map[string]*models.User{user.Username: user},
		hasher:    hasher,
		dummyHash: dummyHash,
	}
}

func (s *stubUserService) user() *models.User { return s.users["ada"] }

func (s *stubUserService) CreateUser(string, string) (*models.User, error) {
	return nil, sql.ErrNoRows
}

func (s *stubUserService) GetUserByUsername(username string) (*models.User, error) {
	user, ok := s.users[username]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return user, nil
}

func (s *stubUserService) GetUserByUUID(id uuid.UUID) (*models.User, error) {
	for _, user := range s.users {
		if user.UUID == id {
			return user, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (s *stubUserService) UpdateUser(*models.User) error          { return nil }
func (s *stubUserService) UpdatePassword(uuid.UUID, string) error { return nil }

func (s *stubUserService) RecordLogin(id uuid.UUID) error {
	s.recordedLogs = append(s.recordedLogs, id)
	return nil
}

func (s *stubUserService) ComparePassword(user *models.User, password string) bool {
	s.compareCalls++
	if user == nil {
		// Mirror the real service: an unknown user still costs a comparison.
		s.hasher.CompareHashAndPassword(s.dummyHash, password)
		return false
	}
	return s.hasher.CompareHashAndPassword(user.PasswordHash, password)
}

// stubIssuer signs with a single in-memory key.
type stubIssuer struct {
	key *ecdsa.PrivateKey
}

func newStubIssuer(t *testing.T) *stubIssuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return &stubIssuer{key: key}
}

func (s *stubIssuer) sign(subject string, tokenType jwt.TokenType, expiary time.Duration) string {
	claims := jwt.NewClaims(
		subject, "test-issuer", []string{"test-audience"},
		[]jwt.AuthenticationMethod{jwt.Password}, tokenType, expiary,
	)
	token, err := jwt.CreateToken(claims, s.key)
	if err != nil {
		panic(err)
	}
	return token
}

func (s *stubIssuer) CreateTokenPair(
	userID string,
	_ []string,
	_ []jwt.AuthenticationMethod,
) (string, string, error) {
	return s.sign(userID, jwt.Access, time.Minute),
		s.sign(userID, jwt.Refresh, time.Hour),
		nil
}

func (s *stubIssuer) VerifyToken(token string) (*jwt.Claims, error) {
	keys := []ecdsa.PrivateKey{*s.key}
	keyFunc, err := jwt.NewKeyfunc(&keys)
	if err != nil {
		return nil, err
	}
	return jwt.VerifyToken(token, keyFunc)
}

func (s *stubIssuer) JSONWebKeySet() ([]jwt.JSONWebKey, error) {
	keys := []ecdsa.PrivateKey{*s.key}
	return jwt.NewJSONWebKeySet(&keys)
}

func newTestHandler(t *testing.T) (http.Handler, *stubUserService, *stubIssuer) {
	t.Helper()

	users := newStubUserService(t)
	issuer := newStubIssuer(t)

	handler, err := NewHandler(NewServer(users, issuer, []string{"test-audience"}))
	require.NoError(t, err)

	return handler, users, issuer
}

func post(t *testing.T, handler http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()

	encoded, err := json.Marshal(body)
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	return recorder
}

func TestCreateTokenReturnsAPair(t *testing.T) {
	handler, users, issuer := newTestHandler(t)

	recorder := post(t, handler, "/auth/token", Authentication{
		Username: "ada",
		Password: testPassword,
	})
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var pair TokenPair
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &pair))
	assert.NotEmpty(t, pair.Access)
	assert.NotEmpty(t, pair.Refresh)

	access, err := issuer.VerifyToken(pair.Access)
	require.NoError(t, err)
	assert.Equal(t, users.user().UUID.String(), access.Subject)
	assert.Equal(t, jwt.Access, access.Type)

	refresh, err := issuer.VerifyToken(pair.Refresh)
	require.NoError(t, err)
	assert.Equal(t, jwt.Refresh, refresh.Type)

	assert.Equal(t, []uuid.UUID{users.user().UUID}, users.recordedLogs)
}

func TestCreateTokenRejectsWrongPassword(t *testing.T) {
	handler, _, _ := newTestHandler(t)

	recorder := post(t, handler, "/auth/token", Authentication{
		Username: "ada",
		Password: "not the right password",
	})

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

// An unknown username and a wrong password must be indistinguishable, both in
// the response and in the work done to produce it.
func TestCreateTokenHidesWhetherUserExists(t *testing.T) {
	handler, users, _ := newTestHandler(t)

	unknown := post(t, handler, "/auth/token", Authentication{
		Username: "grace",
		Password: testPassword,
	})
	comparesAfterUnknown := users.compareCalls

	known := post(t, handler, "/auth/token", Authentication{
		Username: "ada",
		Password: "not the right password",
	})

	assert.Equal(t, http.StatusUnauthorized, unknown.Code)
	assert.Equal(t, http.StatusUnauthorized, known.Code)
	assert.JSONEq(t, unknown.Body.String(), known.Body.String())
	assert.Equal(t, 1, comparesAfterUnknown, "an unknown user must still cost a comparison")
}

func TestCreateTokenValidatesTheBody(t *testing.T) {
	handler, _, _ := newTestHandler(t)

	// The spec requires at least 12 characters.
	recorder := post(t, handler, "/auth/token", Authentication{
		Username: "ada",
		Password: "short",
	})

	require.Equal(t, http.StatusBadRequest, recorder.Code)

	var response Error
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.Fields)
	assert.Contains(t, *response.Fields, "password")
}

func TestRefreshTokenIssuesANewPair(t *testing.T) {
	handler, users, issuer := newTestHandler(t)

	refreshToken := issuer.sign(users.user().UUID.String(), jwt.Refresh, time.Hour)

	recorder := post(t, handler, "/auth/token/refresh", Refresh{Refresh: refreshToken})
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var pair TokenPair
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &pair))

	claims, err := issuer.VerifyToken(pair.Access)
	require.NoError(t, err)
	assert.Equal(t, users.user().UUID.String(), claims.Subject)
}

// An access token must not be exchangeable for a new pair.
func TestRefreshTokenRejectsAnAccessToken(t *testing.T) {
	handler, users, issuer := newTestHandler(t)

	accessToken := issuer.sign(users.user().UUID.String(), jwt.Access, time.Hour)

	recorder := post(t, handler, "/auth/token/refresh", Refresh{Refresh: accessToken})
	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func TestRefreshTokenRejectsExpiredToken(t *testing.T) {
	handler, users, issuer := newTestHandler(t)

	expired := issuer.sign(users.user().UUID.String(), jwt.Refresh, -time.Hour)

	recorder := post(t, handler, "/auth/token/refresh", Refresh{Refresh: expired})
	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func TestRefreshTokenRejectsUnknownUser(t *testing.T) {
	handler, _, issuer := newTestHandler(t)

	orphaned := issuer.sign(uuid.NewV7().String(), jwt.Refresh, time.Hour)

	recorder := post(t, handler, "/auth/token/refresh", Refresh{Refresh: orphaned})
	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func TestJwksPublishesVerificationKeys(t *testing.T) {
	handler, _, issuer := newTestHandler(t)

	request := httptest.NewRequest(http.MethodGet, "/auth/.well-known/jwks.json", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var set JsonWebKeySet
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &set))
	require.Len(t, set.Keys, 1)

	assert.Equal(t, "EC", set.Keys[0].Kty)
	assert.Equal(t, "P-256", set.Keys[0].Crv)
	assert.Equal(t, "ES256", set.Keys[0].Alg)

	// The published key ID must match the one stamped on issued tokens.
	expected, err := jwt.KeyID(&issuer.key.PublicKey)
	require.NoError(t, err)
	assert.Equal(t, expected, set.Keys[0].Kid)
}

// failingIssuer stands in for a JWT service whose key material is unusable.
type failingIssuer struct {
	stubIssuer
}

const secretDetail = "private key /etc/secrets/key.pem is unreadable"

func (f *failingIssuer) CreateTokenPair(
	string,
	[]string,
	[]jwt.AuthenticationMethod,
) (string, string, error) {
	return "", "", errors.New(secretDetail)
}

// A failure inside a handler must not describe itself to the caller.
func TestInternalErrorsDoNotLeakDetails(t *testing.T) {
	users := newStubUserService(t)
	issuer := &failingIssuer{stubIssuer: *newStubIssuer(t)}

	handler, err := NewHandler(NewServer(users, issuer, []string{"test-audience"}))
	require.NoError(t, err)

	recorder := post(t, handler, "/auth/token", Authentication{
		Username: "ada",
		Password: testPassword,
	})

	require.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), secretDetail)
	assert.NotContains(t, recorder.Body.String(), "/etc/secrets")

	var response Error
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "an unexpected error occurred", response.Message)
}
