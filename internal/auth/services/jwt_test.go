package services

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	keyreplacer "github.com/franco-grobler/streamy-backend/internal/key-replacer"
	"github.com/franco-grobler/streamy-backend/pkg/fs"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

// newTestJwtService builds a service over a temporary key directory, without
// going through the configuration file that NewJwtService reads.
func newTestJwtService(t *testing.T) (*JwtService, string) {
	t.Helper()

	keyDir := t.TempDir()
	fileSystem := fs.NewLocal()
	require.NoError(t, keyreplacer.WritePrivateKey(fileSystem, keyDir))

	service := &JwtService{
		fileSystem:      fileSystem,
		keyPath:         keyDir,
		issuer:          "test-issuer",
		accessLifetime:  5 * time.Minute,
		refreshLifetime: 2 * time.Hour,
	}
	require.NoError(t, service.Reload())

	return service, keyDir
}

// writeKeyAs writes a fresh private key under a chosen file name.
func writeKeyAs(t *testing.T, keyDir, name string) {
	t.Helper()

	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalECPrivateKey(privateKey)
	require.NoError(t, err)

	encoded := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, name), encoded, 0o600))
}

func TestJwtServiceSignsAndVerifies(t *testing.T) {
	service, _ := newTestJwtService(t)

	token, err := service.CreateToken("subject", []string{"audience"}, jwt.Access)
	require.NoError(t, err)

	claims, err := service.VerifyToken(token)
	require.NoError(t, err)
	assert.Equal(t, "subject", claims.Subject)
	assert.Equal(t, jwt.Access, claims.Type)
}

func TestJwtServiceCreateTokenPair(t *testing.T) {
	service, _ := newTestJwtService(t)

	access, refresh, err := service.CreateTokenPair(
		"subject",
		[]string{"audience"},
		[]jwt.AuthenticationMethod{jwt.Password},
	)
	require.NoError(t, err)

	accessClaims, err := service.VerifyToken(access)
	require.NoError(t, err)
	refreshClaims, err := service.VerifyToken(refresh)
	require.NoError(t, err)

	assert.Equal(t, jwt.Access, accessClaims.Type)
	assert.Equal(t, jwt.Refresh, refreshClaims.Type)

	// The refresh token must outlive the access token, or it could never be
	// used to replace one.
	assert.True(
		t,
		refreshClaims.ExpiresAt.After(accessClaims.ExpiresAt.Time),
		"the refresh token should expire after the access token",
	)
}

// A token signed before a rotation must stay verifiable afterwards, while new
// tokens are signed with the fresh key.
func TestJwtServiceReloadPicksUpNewKeys(t *testing.T) {
	service, keyDir := newTestJwtService(t)

	oldToken, err := service.CreateToken("subject", []string{"audience"}, jwt.Access)
	require.NoError(t, err)

	// Key file names carry a one second resolution timestamp, so a rotation is
	// simulated with an explicitly named file rather than a second write in
	// the same second.
	writeKeyAs(t, keyDir, "9999999999-private-key.pem")
	require.NoError(t, service.Reload())

	entries, err := os.ReadDir(keyDir)
	require.NoError(t, err)
	require.Len(t, entries, 2, "the rotation should have left two keys")

	_, err = service.VerifyToken(oldToken)
	assert.NoError(t, err, "tokens signed before the rotation must still verify")

	newToken, err := service.CreateToken("subject", []string{"audience"}, jwt.Access)
	require.NoError(t, err)
	_, err = service.VerifyToken(newToken)
	assert.NoError(t, err)
}

func TestJwtServiceJSONWebKeySet(t *testing.T) {
	service, _ := newTestJwtService(t)

	keys, err := service.JSONWebKeySet()
	require.NoError(t, err)
	require.Len(t, keys, 1)

	// The key replacer generates P-256 keys, which sign with ES256.
	assert.Equal(t, "P-256", keys[0].Curve)
	assert.Equal(t, "ES256", keys[0].Algorithm)
	assert.NotEmpty(t, keys[0].KeyID)
}

func TestJwtServiceReloadFailsWithoutKeys(t *testing.T) {
	service := &JwtService{
		fileSystem: fs.NewLocal(),
		keyPath:    filepath.Join(t.TempDir(), "empty"),
	}
	assert.Error(t, service.Reload())
}

// A new key must not sign until every process verifying tokens has had time
// to load it, or tokens it signs are rejected wherever it is still unknown.
func TestPickSigningKeyWaitsForNewKeys(t *testing.T) {
	now := time.Now()
	key := func(age time.Duration) keyreplacer.Key {
		privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		return keyreplacer.Key{PrivateKey: *privateKey, Written: now.Add(-age)}
	}

	fresh, settled, old := key(time.Minute), key(13*time.Hour), key(25*time.Hour)

	tests := []struct {
		name string
		keys []keyreplacer.Key
		want *keyreplacer.Key
	}{
		{"the newest settled key signs", []keyreplacer.Key{fresh, settled, old}, &settled},
		{"a settled newest key signs", []keyreplacer.Key{settled, old}, &settled},
		{
			"with every key fresh, the oldest signs",
			[]keyreplacer.Key{fresh, key(2 * time.Minute)},
			nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := pickSigningKey(tt.keys, now)
			require.NoError(t, err)
			want := tt.want
			if want == nil {
				want = &tt.keys[len(tt.keys)-1]
			}
			assert.True(t, got.Equal(&want.PrivateKey))
		})
	}

	_, err := pickSigningKey(nil, now)
	assert.ErrorIs(t, err, jwt.ErrNoKeys)
}
