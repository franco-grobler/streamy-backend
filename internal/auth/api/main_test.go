package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

const testPassword = "correct horse battery staple"

// secretDetail stands in for an internal error message that must never reach
// a caller.
const secretDetail = "private key /etc/secrets/key.pem is unreadable"

// stubUserService serves users from memory, standing in for the database.
type stubUserService struct {
	users        map[string]*models.User
	hasher       hashers.Hasher
	dummyHash    string
	recordedLogs []uuid.UUID
	compareCalls int

	// lookupErr, when set, is returned by every lookup in place of a result,
	// as a database that has gone away would.
	lookupErr error
	// recordErr, when set, is returned by RecordLogin.
	recordErr error

	// deletedAccounts lists the accounts DeleteAccount was asked to delete,
	// and deleteErr, when set, is what it fails with.
	deletedAccounts []uuid.UUID
	deleteErr       error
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
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	user, ok := s.users[username]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return user, nil
}

func (s *stubUserService) GetUserByUUID(id uuid.UUID) (*models.User, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	for _, user := range s.users {
		if user.UUID == id {
			return user, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (s *stubUserService) UpdateUser(*models.User) error          { return nil }
func (s *stubUserService) UpdatePassword(uuid.UUID, string) error { return nil }
func (s *stubUserService) DeleteUser(uuid.UUID) error             { return nil }

func (s *stubUserService) DeleteAccount(_ context.Context, id uuid.UUID) error {
	s.deletedAccounts = append(s.deletedAccounts, id)
	return s.deleteErr
}

func (s *stubUserService) RecordLogin(id uuid.UUID) error {
	s.recordedLogs = append(s.recordedLogs, id)
	return s.recordErr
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

	// issueErr and jwksErr, when set, make the matching method fail as a JWT
	// service with unusable key material would.
	issueErr error
	jwksErr  error

	// What the last CreateTokenPair call was asked for.
	issuedAudience []string
	issuedMethods  []jwt.AuthenticationMethod
}

func newStubIssuer(t *testing.T) *stubIssuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return &stubIssuer{key: key}
}

func (s *stubIssuer) signWith(
	subject string,
	tokenType jwt.TokenType,
	expiary time.Duration,
	methods []jwt.AuthenticationMethod,
) string {
	claims := jwt.NewClaims(
		subject, "test-issuer", []string{"test-audience"},
		methods, tokenType, expiary,
	)
	token, err := jwt.CreateToken(claims, s.key)
	if err != nil {
		panic(err)
	}
	return token
}

func (s *stubIssuer) sign(subject string, tokenType jwt.TokenType, expiary time.Duration) string {
	return s.signWith(subject, tokenType, expiary, []jwt.AuthenticationMethod{jwt.Password})
}

func (s *stubIssuer) CreateTokenPair(
	userID string,
	audience []string,
	methods []jwt.AuthenticationMethod,
) (string, string, error) {
	s.issuedAudience = audience
	s.issuedMethods = methods
	if s.issueErr != nil {
		return "", "", s.issueErr
	}
	return s.signWith(userID, jwt.Access, time.Minute, methods),
		s.signWith(userID, jwt.Refresh, time.Hour, methods),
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
	if s.jwksErr != nil {
		return nil, s.jwksErr
	}
	keys := []ecdsa.PrivateKey{*s.key}
	return jwt.NewJSONWebKeySet(&keys)
}

func newTestHandler(t *testing.T) (http.Handler, *stubUserService, *stubIssuer) {
	t.Helper()

	users := newStubUserService(t)
	issuer := newStubIssuer(t)

	handler := NewHandler(NewService(users, issuer, []string{"test-audience"}),
		authn.New(issuer, "test-issuer"))

	return handler, users, issuer
}

// send serves one request with a raw body.
func send(
	t *testing.T,
	handler http.Handler,
	method, path, body string,
) *httptest.ResponseRecorder {
	t.Helper()

	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	return recorder
}

// post serves one request with body encoded as JSON.
func post(t *testing.T, handler http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()

	encoded, err := json.Marshal(body)
	require.NoError(t, err)

	return send(t, handler, http.MethodPost, path, string(encoded))
}

func getJwks(handler http.Handler) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/auth/.well-known/jwks.json", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func credentials(username, password string) map[string]any {
	return map[string]any{"username": username, "password": password}
}

// requireProblem asserts the response is an RFC 9457 problem with the given
// status and returns it.
func requireProblem(
	t *testing.T,
	recorder *httptest.ResponseRecorder,
	status int,
) apierr.Problem {
	t.Helper()

	require.Equal(t, status, recorder.Code, recorder.Body.String())
	assert.Equal(t, apierr.ContentType, recorder.Header().Get("Content-Type"))

	var problem apierr.Problem
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &problem))
	assert.Equal(t, status, problem.Status)
	assert.NotEmpty(t, problem.Title)

	return problem
}

// requireFieldError asserts the problem is a validation failure naming the
// given body field with the given slug.
func requireFieldError(t *testing.T, problem apierr.Problem, field, slug string) {
	t.Helper()

	assert.Equal(t, apierr.SlugValidation, problem.Type)
	for _, fieldErr := range problem.Errors {
		if len(fieldErr.Loc) == 2 && fieldErr.Loc[0] == "body" && fieldErr.Loc[1] == field {
			assert.Equal(t, slug, fieldErr.Type, fieldErr.Msg)
			return
		}
	}
	t.Fatalf("no error for body.%s in %+v", field, problem.Errors)
}

func TestCreateTokenReturnsAPair(t *testing.T) {
	handler, users, issuer := newTestHandler(t)

	recorder := post(t, handler, "/auth/token", credentials("ada", testPassword))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))

	var pair CreateTokenResponse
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

	assert.Equal(t, []string{"test-audience"}, issuer.issuedAudience)
	assert.Equal(t, []jwt.AuthenticationMethod{jwt.Password}, issuer.issuedMethods)
	assert.Equal(t, []uuid.UUID{users.user().UUID}, users.recordedLogs)
}

// The password length bounds are inclusive.
func TestCreateTokenAcceptsBoundaryLengths(t *testing.T) {
	handler, users, _ := newTestHandler(t)

	for _, password := range []string{strings.Repeat("a", 12), strings.Repeat("a", 256)} {
		recorder := post(t, handler, "/auth/token", credentials("ada", password))
		// The password is wrong, but it was allowed as far as the comparison.
		requireProblem(t, recorder, http.StatusUnauthorized)
	}
	assert.Equal(t, 2, users.compareCalls)
}

// A failure to record the login is not worth failing an authenticated user.
func TestCreateTokenSucceedsWhenRecordingTheLoginFails(t *testing.T) {
	handler, users, _ := newTestHandler(t)
	users.recordErr = errors.New("last_login could not be written")

	recorder := post(t, handler, "/auth/token", credentials("ada", testPassword))

	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func TestCreateTokenRejectsWrongPassword(t *testing.T) {
	handler, users, _ := newTestHandler(t)

	recorder := post(t, handler, "/auth/token", credentials("ada", "not the right password"))

	problem := requireProblem(t, recorder, http.StatusUnauthorized)
	assert.Equal(t, apierr.SlugUnauthorized, problem.Type)
	assert.Equal(t, detailInvalidCredentials, problem.Detail)
	assert.Equal(t, "/auth/token", problem.Instance)
	assert.Empty(t, users.recordedLogs)
}

// An unknown username and a wrong password must be indistinguishable, both in
// the response and in the work done to produce it.
func TestCreateTokenHidesWhetherUserExists(t *testing.T) {
	handler, users, _ := newTestHandler(t)

	unknown := post(t, handler, "/auth/token", credentials("grace", testPassword))
	comparesAfterUnknown := users.compareCalls

	known := post(t, handler, "/auth/token", credentials("ada", "not the right password"))

	assert.Equal(t, http.StatusUnauthorized, unknown.Code)
	assert.Equal(t, http.StatusUnauthorized, known.Code)
	assert.Equal(t, unknown.Header(), known.Header())
	assert.JSONEq(t, unknown.Body.String(), known.Body.String())
	assert.Equal(t, 1, comparesAfterUnknown, "an unknown user must still cost a comparison")
	assert.Equal(t, 2, users.compareCalls)
}

func TestCreateTokenValidatesTheBody(t *testing.T) {
	tests := []struct {
		name  string
		body  map[string]any
		field string
		slug  string
	}{
		{
			name:  "password too short",
			body:  credentials("ada", strings.Repeat("a", 11)),
			field: "password",
			slug:  "string_too_short",
		},
		{
			name:  "password too long",
			body:  credentials("ada", strings.Repeat("a", 257)),
			field: "password",
			slug:  "string_too_long",
		},
		{
			name:  "empty username",
			body:  credentials("", testPassword),
			field: "username",
			slug:  "string_too_short",
		},
		{
			name:  "username too long",
			body:  credentials(strings.Repeat("a", 151), testPassword),
			field: "username",
			slug:  "string_too_long",
		},
		{
			name:  "missing username",
			body:  map[string]any{"password": testPassword},
			field: "username",
			slug:  "missing",
		},
		{
			name:  "missing password",
			body:  map[string]any{"username": "ada"},
			field: "password",
			slug:  "missing",
		},
		{
			name:  "password of the wrong type",
			body:  map[string]any{"username": "ada", "password": 123456789012},
			field: "",
			slug:  "json_invalid",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, users, _ := newTestHandler(t)

			recorder := post(t, handler, "/auth/token", tt.body)

			problem := requireProblem(t, recorder, http.StatusUnprocessableEntity)
			if tt.field == "" {
				require.Len(t, problem.Errors, 1)
				assert.Equal(t, tt.slug, problem.Errors[0].Type)
			} else {
				requireFieldError(t, problem, tt.field, tt.slug)
			}
			assert.Zero(t, users.compareCalls, "an invalid request must not reach the handler")
		})
	}
}

// A body that is not JSON at all, or is absent, never reaches the handler.
func TestTokenEndpointsRejectUndecodableBodies(t *testing.T) {
	for _, path := range []string{"/auth/token", "/auth/token/refresh"} {
		for name, tt := range map[string]struct {
			body  string
			slugs []string
		}{
			"malformed": {body: `{"username": "ada",`, slugs: []string{"json_invalid"}},
			"not JSON":  {body: "username=ada", slugs: []string{"json_invalid"}},
			// go-api-gen v0.2.1 reports an absent body as json_invalid
			// although it has a branch for missing; either is a refusal.
			"empty": {body: "", slugs: []string{"json_invalid", "missing"}},
		} {
			t.Run(path+"/"+name, func(t *testing.T) {
				handler, users, issuer := newTestHandler(t)

				recorder := send(t, handler, http.MethodPost, path, tt.body)

				problem := requireProblem(t, recorder, http.StatusUnprocessableEntity)
				require.Len(t, problem.Errors, 1)
				assert.Contains(t, tt.slugs, problem.Errors[0].Type)
				assert.Equal(t, []any{"body"}, problem.Errors[0].Loc)
				assert.Zero(t, users.compareCalls)
				assert.Nil(t, issuer.issuedMethods)
			})
		}
	}
}

func TestCreateTokenReportsALookupFailureWithoutDetail(t *testing.T) {
	handler, users, _ := newTestHandler(t)
	users.lookupErr = errors.New(secretDetail)

	recorder := post(t, handler, "/auth/token", credentials("ada", testPassword))

	requireInternalProblem(t, recorder)
}

// A failure inside a handler must not describe itself to the caller.
func TestInternalErrorsDoNotLeakDetails(t *testing.T) {
	handler, users, issuer := newTestHandler(t)
	issuer.issueErr = errors.New(secretDetail)

	recorder := post(t, handler, "/auth/token", credentials("ada", testPassword))

	requireInternalProblem(t, recorder)
	assert.Empty(t, users.recordedLogs, "a login that issued nothing is not recorded")
}

func requireInternalProblem(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()

	assert.NotContains(t, recorder.Body.String(), secretDetail)
	assert.NotContains(t, recorder.Body.String(), "/etc/secrets")

	problem := requireProblem(t, recorder, http.StatusInternalServerError)
	assert.Equal(t, apierr.SlugInternal, problem.Type)
	assert.Equal(t, "Internal server error", problem.Title)
	assert.Empty(t, problem.Detail)
}

func TestRefreshTokenIssuesANewPair(t *testing.T) {
	handler, users, issuer := newTestHandler(t)

	// The new pair keeps the authentication methods of the original login.
	methods := []jwt.AuthenticationMethod{jwt.Password, jwt.OneTimePassword}
	refreshToken := issuer.signWith(users.user().UUID.String(), jwt.Refresh, time.Hour, methods)

	recorder := post(t, handler, "/auth/token/refresh", map[string]any{"refresh": refreshToken})
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var pair CreateTokenResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &pair))

	claims, err := issuer.VerifyToken(pair.Access)
	require.NoError(t, err)
	assert.Equal(t, users.user().UUID.String(), claims.Subject)
	assert.Equal(t, jwt.Access, claims.Type)

	refreshed, err := issuer.VerifyToken(pair.Refresh)
	require.NoError(t, err)
	assert.Equal(t, jwt.Refresh, refreshed.Type)

	assert.Equal(t, methods, issuer.issuedMethods)
	assert.Equal(t, []string{"test-audience"}, issuer.issuedAudience)
	assert.Empty(t, users.recordedLogs, "a refresh is not a login")
}

func TestRefreshTokenRejectsInvalidTokens(t *testing.T) {
	_, users, issuer := newTestHandler(t)
	subject := users.user().UUID.String()

	foreign := newStubIssuer(t)

	tests := map[string]string{
		// An access token must not be exchangeable for a new pair.
		"access token":    issuer.sign(subject, jwt.Access, time.Hour),
		"expired":         issuer.sign(subject, jwt.Refresh, -time.Hour),
		"unknown user":    issuer.sign(uuid.NewV7().String(), jwt.Refresh, time.Hour),
		"non-UUID sub":    issuer.sign("ada", jwt.Refresh, time.Hour),
		"foreign key":     foreign.sign(subject, jwt.Refresh, time.Hour),
		"not a JWT":       "not-a-token",
		"tampered":        issuer.sign(subject, jwt.Refresh, time.Hour) + "x",
		"untyped refresh": issuer.sign(subject, "", time.Hour),
	}

	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			handler := NewHandler(NewService(users, issuer, []string{"test-audience"}),
				authn.New(issuer, "test-issuer"))

			recorder := post(t, handler, "/auth/token/refresh", map[string]any{"refresh": token})

			problem := requireProblem(t, recorder, http.StatusUnauthorized)
			assert.Equal(t, apierr.SlugUnauthorized, problem.Type)
			assert.Equal(t, detailInvalidRefreshToken, problem.Detail)
			assert.Equal(t, "/auth/token/refresh", problem.Instance)
		})
	}
}

func TestRefreshTokenValidatesTheBody(t *testing.T) {
	tests := map[string]struct {
		body map[string]any
		slug string
	}{
		"empty token":   {body: map[string]any{"refresh": ""}, slug: "string_too_short"},
		"missing token": {body: map[string]any{}, slug: "missing"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			handler, _, issuer := newTestHandler(t)

			recorder := post(t, handler, "/auth/token/refresh", tt.body)

			problem := requireProblem(t, recorder, http.StatusUnprocessableEntity)
			requireFieldError(t, problem, "refresh", tt.slug)
			assert.Nil(t, issuer.issuedMethods, "an invalid request must not reach the handler")
		})
	}
}

func TestRefreshTokenReportsALookupFailureWithoutDetail(t *testing.T) {
	handler, users, issuer := newTestHandler(t)
	refreshToken := issuer.sign(users.user().UUID.String(), jwt.Refresh, time.Hour)
	users.lookupErr = errors.New(secretDetail)

	recorder := post(t, handler, "/auth/token/refresh", map[string]any{"refresh": refreshToken})

	requireInternalProblem(t, recorder)
}

func TestRefreshTokenReportsAnIssueFailureWithoutDetail(t *testing.T) {
	handler, users, issuer := newTestHandler(t)
	refreshToken := issuer.sign(users.user().UUID.String(), jwt.Refresh, time.Hour)
	issuer.issueErr = errors.New(secretDetail)

	recorder := post(t, handler, "/auth/token/refresh", map[string]any{"refresh": refreshToken})

	requireInternalProblem(t, recorder)
}

func TestJwksPublishesVerificationKeys(t *testing.T) {
	handler, _, issuer := newTestHandler(t)

	recorder := getJwks(handler)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))

	var set GetJwksResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &set))
	require.Len(t, set.Keys, 1)

	key := set.Keys[0]
	assert.Equal(t, "EC", key.Kty)
	assert.Equal(t, "P-256", key.Crv)
	assert.Equal(t, "ES256", key.Alg)
	assert.Equal(t, "sig", key.Use)
	assert.NotEmpty(t, key.X)
	assert.NotEmpty(t, key.Y)

	// The published key ID must match the one stamped on issued tokens.
	expected, err := jwt.KeyID(&issuer.key.PublicKey)
	require.NoError(t, err)
	assert.Equal(t, expected, key.Kid)

	// Every member the specification requires is on the wire.
	var raw struct {
		Keys []map[string]any `json:"keys"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &raw))
	for _, member := range []string{"kty", "crv", "x", "y", "kid", "use", "alg"} {
		assert.Contains(t, raw.Keys[0], member)
	}
}

// An empty key set is still a key set: it serialises as an empty list, not as
// null, which a verifier would reject.
func TestJwksPublishesAnEmptySet(t *testing.T) {
	users := newStubUserService(t)
	issuer := emptyIssuer{newStubIssuer(t)}
	handler := NewHandler(NewService(users, issuer, nil), authn.New(issuer, "test-issuer"))

	recorder := getJwks(handler)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.JSONEq(t, `{"keys": []}`, recorder.Body.String())
}

type emptyIssuer struct{ *stubIssuer }

func (emptyIssuer) JSONWebKeySet() ([]jwt.JSONWebKey, error) { return nil, nil }

func TestJwksReportsAnUnavailableKeySet(t *testing.T) {
	handler, _, issuer := newTestHandler(t)
	issuer.jwksErr = errors.New(secretDetail)

	recorder := getJwks(handler)

	assert.NotContains(t, recorder.Body.String(), secretDetail)
	problem := requireProblem(t, recorder, http.StatusInternalServerError)
	assert.Equal(t, apierr.SlugInternal, problem.Type)
	assert.Equal(t, detailKeySetUnavailable, problem.Detail)
	assert.Equal(t, "/auth/.well-known/jwks.json", problem.Instance)
}

func TestRoutesAreLimitedToTheSpecification(t *testing.T) {
	handler, _, _ := newTestHandler(t)

	tests := []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/auth/token", http.StatusMethodNotAllowed},
		{http.MethodPost, "/auth/.well-known/jwks.json", http.StatusMethodNotAllowed},
		{http.MethodGet, "/auth/unknown", http.StatusNotFound},
		{http.MethodDelete, "/auth/account/deletion", http.StatusMethodNotAllowed},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			request := httptest.NewRequest(tt.method, tt.path, bytes.NewReader(nil))
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			assert.Equal(t, tt.status, recorder.Code)
		})
	}
}

// deleteAccount asks to delete the account token belongs to, sending body as
// JSON; an empty token sends no Authorization header.
func deleteAccount(
	t *testing.T,
	handler http.Handler,
	token string,
	body any,
) *httptest.ResponseRecorder {
	t.Helper()

	encoded, err := json.Marshal(body)
	require.NoError(t, err)

	request := httptest.NewRequest(http.MethodPost, "/auth/account/deletion",
		bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	return recorder
}

func TestDeleteAccountWithThePassword(t *testing.T) {
	handler, users, issuer := newTestHandler(t)
	token := issuer.sign(users.user().UUID.String(), jwt.Access, time.Hour)

	recorder := deleteAccount(t, handler, token, map[string]any{"password": testPassword})

	require.Equal(t, http.StatusAccepted, recorder.Code, recorder.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	assert.Contains(t, body["message"], "being deleted", "accepted, not done")
	assert.Equal(t, []uuid.UUID{users.user().UUID}, users.deletedAccounts)
	assert.Equal(t, 1, users.compareCalls, "the password is checked, at its full cost")
}

func TestDeleteAccountRefusesAWrongPassword(t *testing.T) {
	handler, users, issuer := newTestHandler(t)
	token := issuer.sign(users.user().UUID.String(), jwt.Access, time.Hour)

	recorder := deleteAccount(t, handler, token, map[string]any{"password": "not the password"})

	problem := requireProblem(t, recorder, http.StatusForbidden)
	assert.Equal(t, apierr.SlugForbidden, problem.Type)
	assert.Equal(t, detailWrongPassword, problem.Detail)
	assert.Empty(t, recorder.Header().Get("WWW-Authenticate"),
		"the token is fine, so nothing tells the client to sign in again")
	assert.Empty(t, users.deletedAccounts, "a signed-in session alone deletes nothing")
}

func TestDeleteAccountValidatesTheBody(t *testing.T) {
	handler, users, issuer := newTestHandler(t)
	token := issuer.sign(users.user().UUID.String(), jwt.Access, time.Hour)

	tests := map[string]struct {
		body any
		slug string
	}{
		"no password":    {map[string]any{}, "missing"},
		"empty password": {map[string]any{"password": ""}, "string_too_short"},
		"too long":       {map[string]any{"password": strings.Repeat("x", 257)}, "string_too_long"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := deleteAccount(t, handler, token, tt.body)

			problem := requireProblem(t, recorder, http.StatusUnprocessableEntity)
			requireFieldError(t, problem, "password", tt.slug)
		})
	}

	assert.Empty(t, users.deletedAccounts)
	assert.Zero(t, users.compareCalls, "validation runs before any hashing")
}

func TestDeleteAccountNeedsAnAccessToken(t *testing.T) {
	handler, users, issuer := newTestHandler(t)
	subject := users.user().UUID.String()

	tests := map[string]string{
		"no token":      "",
		"refresh token": issuer.sign(subject, jwt.Refresh, time.Hour),
		"expired":       issuer.sign(subject, jwt.Access, -time.Hour),
		"not a JWT":     "not-a-token",
	}

	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := deleteAccount(t, handler, token, map[string]any{"password": testPassword})

			requireProblem(t, recorder, http.StatusUnauthorized)
		})
	}

	assert.Empty(t, users.deletedAccounts)
	assert.Zero(t, users.compareCalls)
}

// A credential that is disabled or gone was deleted already, so a client that
// lost the first answer and asks again is told the same.
func TestDeleteAccountRepeated(t *testing.T) {
	handler, users, issuer := newTestHandler(t)
	token := issuer.sign(uuid.NewV7().String(), jwt.Access, time.Hour)

	recorder := deleteAccount(t, handler, token, map[string]any{"password": "anything"})

	require.Equal(t, http.StatusAccepted, recorder.Code, recorder.Body.String())
	assert.Empty(t, users.deletedAccounts, "nothing is left to delete")
}

func TestDeleteAccountFailuresDoNotLeakDetails(t *testing.T) {
	tests := map[string]func(*stubUserService){
		"lookup": func(u *stubUserService) { u.lookupErr = errors.New(secretDetail) },
		"delete": func(u *stubUserService) { u.deleteErr = errors.New(secretDetail) },
	}

	for name, breakIt := range tests {
		t.Run(name, func(t *testing.T) {
			handler, users, issuer := newTestHandler(t)
			token := issuer.sign(users.user().UUID.String(), jwt.Access, time.Hour)
			breakIt(users)

			recorder := deleteAccount(t, handler, token, map[string]any{"password": testPassword})

			assert.NotContains(t, recorder.Body.String(), secretDetail)
			problem := requireProblem(t, recorder, http.StatusInternalServerError)
			assert.Equal(t, apierr.SlugInternal, problem.Type)
		})
	}
}

// Reached without a caller, as a direct call would be, the handler still
// refuses rather than deleting anyone.
func TestDeleteAccountRequiresACaller(t *testing.T) {
	users := newStubUserService(t)
	service := NewService(users, newStubIssuer(t), nil)

	_, err := service.DeleteAccount(t.Context(), DeleteAccountRequest{})
	require.Error(t, err)
	assert.Empty(t, users.deletedAccounts)
}
