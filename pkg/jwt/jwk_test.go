package jwt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSigningMethodFollowsCurve(t *testing.T) {
	cases := map[string]struct {
		curve elliptic.Curve
		alg   string
	}{
		"P-256": {elliptic.P256(), "ES256"},
		"P-384": {elliptic.P384(), "ES384"},
		"P-521": {elliptic.P521(), "ES512"},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			method, err := SigningMethodFor(testCase.curve)
			require.NoError(t, err)
			assert.Equal(t, testCase.alg, method.Alg())
		})
	}
}

func TestSigningMethodRejectsUnsupportedCurve(t *testing.T) {
	_, err := SigningMethodFor(elliptic.P224())
	assert.ErrorIs(t, err, ErrUnsupportedCurve)
}

// The key replacer generates P-521 keys, so a token must be signable with one.
func TestCreateTokenWithP521Key(t *testing.T) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)

	claims := NewClaims(
		"subject", "issuer", jwt.ClaimStrings{"audience"},
		[]AuthenticationMethod{Password}, Access, time.Minute,
	)

	token, err := CreateToken(claims, privateKey)
	require.NoError(t, err)
	assert.NotEmpty(t, token)

	keys := []ecdsa.PrivateKey{*privateKey}
	keyFunc, err := NewKeyfunc(&keys)
	require.NoError(t, err)

	verified, err := VerifyToken(token, keyFunc)
	require.NoError(t, err)
	assert.Equal(t, "subject", verified.Subject)
	assert.Equal(t, Access, verified.Type)
}

func TestKeyIDIsStableAndDistinct(t *testing.T) {
	first, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	second, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	firstID, err := KeyID(&first.PublicKey)
	require.NoError(t, err)
	repeatID, err := KeyID(&first.PublicKey)
	require.NoError(t, err)
	secondID, err := KeyID(&second.PublicKey)
	require.NoError(t, err)

	assert.Equal(t, firstID, repeatID, "the same key must always yield the same ID")
	assert.NotEqual(t, firstID, secondID)
}

func TestNewJSONWebKeySet(t *testing.T) {
	first, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)
	second, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	keys := []ecdsa.PrivateKey{*first, *second}
	set, err := NewJSONWebKeySet(&keys)
	require.NoError(t, err)
	require.Len(t, set, 2)

	assert.Equal(t, "EC", set[0].KeyType)
	assert.Equal(t, "P-521", set[0].Curve)
	assert.Equal(t, "ES512", set[0].Algorithm)
	assert.Equal(t, "sig", set[0].Use)
	assert.Equal(t, "P-256", set[1].Curve)
	assert.Equal(t, "ES256", set[1].Algorithm)

	// RFC 7518 requires the coordinates be padded to the curve's full width.
	x, err := base64.RawURLEncoding.DecodeString(set[0].X)
	require.NoError(t, err)
	assert.Len(t, x, 66, "a P-521 coordinate is 66 octets")

	x, err = base64.RawURLEncoding.DecodeString(set[1].X)
	require.NoError(t, err)
	assert.Len(t, x, 32, "a P-256 coordinate is 32 octets")
}

func TestNewJSONWebKeySetRejectsNil(t *testing.T) {
	_, err := NewJSONWebKeySet(nil)
	assert.ErrorIs(t, err, ErrNoKeys)
}

// A key published in the set must come back as the same public key, so a
// service holding only the JWKS verifies what auth signed.
func TestParseJSONWebKeyRoundTrips(t *testing.T) {
	for name, curve := range map[string]elliptic.Curve{
		"P-256": elliptic.P256(),
		"P-384": elliptic.P384(),
		"P-521": elliptic.P521(),
	} {
		t.Run(name, func(t *testing.T) {
			private, err := ecdsa.GenerateKey(curve, rand.Reader)
			require.NoError(t, err)
			jwk, err := NewJSONWebKey(&private.PublicKey)
			require.NoError(t, err)

			public, err := ParseJSONWebKey(*jwk)

			require.NoError(t, err)
			assert.True(t, private.PublicKey.Equal(public))
		})
	}
}

func TestParseJSONWebKeyRefusesWhatItCannotUse(t *testing.T) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	good, err := NewJSONWebKey(&private.PublicKey)
	require.NoError(t, err)

	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	otherKey, err := NewJSONWebKey(&other.PublicKey)
	require.NoError(t, err)

	cases := map[string]func(k *JSONWebKey){
		"an RSA key":             func(k *JSONWebKey) { k.KeyType = "RSA" },
		"an unknown curve":       func(k *JSONWebKey) { k.Curve = "P-192" },
		"x is not base64url":     func(k *JSONWebKey) { k.X = "not base64!" },
		"y is short":             func(k *JSONWebKey) { k.Y = k.Y[:10] },
		"x is empty":             func(k *JSONWebKey) { k.X = "" },
		"the point is off-curve": func(k *JSONWebKey) { k.Y = otherKey.Y },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			k := *good
			mutate(&k)

			_, err := ParseJSONWebKey(k)

			assert.Error(t, err)
		})
	}
}
