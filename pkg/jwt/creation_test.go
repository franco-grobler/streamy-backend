package jwt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
)

func TestNewClaims(t *testing.T) {
	subject := "test-subject"
	issuer := "test-issuer"
	audience := jwt.ClaimStrings{"test-audience"}
	tokenType := Access
	expiary := 15 * time.Minute

	claims := NewClaims(
		subject,
		issuer,
		audience,
		[]AuthenticationMethod{Password},
		tokenType,
		expiary,
	)

	assert.Equal(t, subject, claims.Subject)
	assert.Equal(t, issuer, claims.Issuer)
	assert.Equal(t, audience, claims.Audience)
	assert.Equal(t, tokenType, claims.Type)
	assert.Equal(t, []AuthenticationMethod{Password}, claims.Method)

	assert.WithinDuration(t, time.Now().Add(15*time.Minute), claims.ExpiresAt.Time, time.Second)
	assert.WithinDuration(t, time.Now(), claims.IssuedAt.Time, time.Second)
	assert.WithinDuration(t, time.Now(), claims.NotBefore.Time, time.Second)
}

func TestCreateToken(t *testing.T) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assert.NoError(t, err)
	expiary := 15 * time.Minute

	claims := NewClaims(
		"test-subject",
		"test-issuer",
		jwt.ClaimStrings{"test-audience"},
		[]AuthenticationMethod{Face},
		Access,
		expiary,
	)

	tokenString, err := CreateToken(claims, privateKey)
	assert.NoError(t, err)
	assert.NotEmpty(t, tokenString)

	parsedToken, err := jwt.ParseWithClaims(
		tokenString,
		&Claims{},
		func(_ *jwt.Token) (any, error) {
			return &privateKey.PublicKey, nil
		})

	assert.NoError(t, err)
	assert.True(t, parsedToken.Valid)

	parsedClaims, ok := parsedToken.Claims.(*Claims)
	assert.True(t, ok)
	assert.Equal(t, claims.Subject, parsedClaims.Subject)
	assert.Equal(t, claims.Issuer, parsedClaims.Issuer)
	assert.Equal(t, claims.Audience, parsedClaims.Audience)
}
