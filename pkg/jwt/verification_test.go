package jwt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testClaims(expiary time.Duration) *Claims {
	return NewClaims(
		"subject", "issuer", jwt.ClaimStrings{"audience"},
		[]AuthenticationMethod{Password}, Access, expiary,
	)
}

// A token must not verify against a key set that does not hold its key.
func TestVerifyTokenRejectsForeignKey(t *testing.T) {
	signing, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	token, err := CreateToken(testClaims(time.Minute), signing)
	require.NoError(t, err)

	keys := []ecdsa.PrivateKey{*other}
	keyFunc, err := NewKeyfunc(&keys)
	require.NoError(t, err)

	_, err = VerifyToken(token, keyFunc)
	assert.ErrorIs(t, err, ErrUnknownKeyID)
}

// During a rotation the set holds both the old and the new key, and tokens
// signed by either must keep verifying.
func TestVerifyTokenAcrossRotation(t *testing.T) {
	older, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	newer, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)

	keys := []ecdsa.PrivateKey{*newer, *older}
	keyFunc, err := NewKeyfunc(&keys)
	require.NoError(t, err)

	for name, key := range map[string]*ecdsa.PrivateKey{"older": older, "newer": newer} {
		t.Run(name, func(t *testing.T) {
			token, err := CreateToken(testClaims(time.Minute), key)
			require.NoError(t, err)

			claims, err := VerifyToken(token, keyFunc)
			require.NoError(t, err)
			assert.Equal(t, "subject", claims.Subject)
		})
	}
}

func TestVerifyTokenRejectsExpired(t *testing.T) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	token, err := CreateToken(testClaims(-time.Minute), privateKey)
	require.NoError(t, err)

	keys := []ecdsa.PrivateKey{*privateKey}
	keyFunc, err := NewKeyfunc(&keys)
	require.NoError(t, err)

	_, err = VerifyToken(token, keyFunc)
	assert.ErrorIs(t, err, jwt.ErrTokenExpired)
}

// A token signed with "none" must never be accepted, whatever it claims.
func TestVerifyTokenRejectsUnsignedToken(t *testing.T) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	unsigned, err := jwt.NewWithClaims(
		jwt.SigningMethodNone,
		testClaims(time.Minute),
	).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)

	keys := []ecdsa.PrivateKey{*privateKey}
	keyFunc, err := NewKeyfunc(&keys)
	require.NoError(t, err)

	_, err = VerifyToken(unsigned, keyFunc)
	assert.Error(t, err)
}

func TestNewKeyfuncRequiresKeys(t *testing.T) {
	empty := []ecdsa.PrivateKey{}
	_, err := NewKeyfunc(&empty)
	assert.ErrorIs(t, err, ErrNoKeys)

	_, err = NewVerificationKeySet(nil)
	assert.ErrorIs(t, err, ErrNoKeys)
}

// The verification key set must hold usable keys, not copies that golang-jwt
// cannot type assert.
func TestVerificationKeySetVerifies(t *testing.T) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	token, err := CreateToken(testClaims(time.Minute), privateKey)
	require.NoError(t, err)

	keys := []ecdsa.PrivateKey{*privateKey}
	keySet, err := NewVerificationKeySet(&keys)
	require.NoError(t, err)

	claims, err := VerifyToken(token, func(*jwt.Token) (any, error) {
		return *keySet, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "subject", claims.Subject)
}
