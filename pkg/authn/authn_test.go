package authn_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

type fakeVerifier struct {
	claims *jwt.Claims
	err    error
}

func (f fakeVerifier) VerifyToken(string) (*jwt.Claims, error) { return f.claims, f.err }

func claims(typ jwt.TokenType, issuer, subject string) *jwt.Claims {
	return &jwt.Claims{
		Type:             typ,
		Method:           []jwt.AuthenticationMethod{jwt.Password},
		RegisteredClaims: gojwt.RegisteredClaims{Issuer: issuer, Subject: subject},
	}
}

func status(t *testing.T, err error) int {
	t.Helper()

	var p *apierr.Problem
	require.ErrorAs(t, err, &p)

	rec := httptest.NewRecorder()
	require.NoError(t, p.Write(rec))
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Bearer")

	return rec.Code
}

func TestBearerAuthAcceptsAccessTokens(t *testing.T) {
	user := uuid.NewV7()
	a := authn.New(
		fakeVerifier{claims: claims(jwt.Access, "streamy-auth", user.String())},
		"streamy-auth",
	)

	ctx, err := a.BearerAuth(t.Context(), &http.Request{}, "token")
	require.NoError(t, err)

	caller, ok := authn.FromContext(ctx)
	require.True(t, ok)
	assert.Equal(t, user, caller.UserID)
	assert.Equal(t, []jwt.AuthenticationMethod{jwt.Password}, caller.Methods)

	got, err := authn.Require(ctx)
	require.NoError(t, err)
	assert.Equal(t, caller, got)
}

func TestBearerAuthRefusals(t *testing.T) {
	user := uuid.NewV7().String()

	cases := map[string]authn.Verifier{
		"bad signature": fakeVerifier{err: errors.New("signature")},
		"refresh token": fakeVerifier{claims: claims(jwt.Refresh, "streamy-auth", user)},
		"untyped token": fakeVerifier{claims: claims("", "streamy-auth", user)},
		"other issuer":  fakeVerifier{claims: claims(jwt.Access, "elsewhere", user)},
		"bad subject":   fakeVerifier{claims: claims(jwt.Access, "streamy-auth", "not-a-uuid")},
	}

	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := authn.New(v, "streamy-auth").BearerAuth(t.Context(), &http.Request{}, "token")
			assert.Equal(t, http.StatusUnauthorized, status(t, err))
		})
	}
}

func TestBearerAuthWithoutIssuerCheck(t *testing.T) {
	a := authn.New(fakeVerifier{claims: claims(jwt.Access, "anyone", uuid.NewV7().String())}, "")

	_, err := a.BearerAuth(t.Context(), &http.Request{}, "token")
	assert.NoError(t, err)
}

func TestRequireWithoutCaller(t *testing.T) {
	_, ok := authn.FromContext(context.Background())
	assert.False(t, ok)

	_, err := authn.Require(context.Background())
	assert.Equal(t, http.StatusUnauthorized, status(t, err))
}

func TestWithCaller(t *testing.T) {
	c := authn.Caller{UserID: uuid.NewV7()}

	got, ok := authn.FromContext(authn.WithCaller(t.Context(), c))
	require.True(t, ok)
	assert.Equal(t, c, got)
}
