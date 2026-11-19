package keyreplacer

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/fs"
)

const keyDir = "secrets"

func newMemoryFS(t *testing.T) fs.FileSystem {
	t.Helper()
	fileSystem := afero.NewMemMapFs()
	require.NoError(t, fileSystem.MkdirAll(keyDir, 0o755))
	return fileSystem
}

// writePublicKey writes the public half of a key, which shares the "key.pem"
// suffix with private keys and must not be mistaken for one.
func writePublicKey(t *testing.T, fileSystem fs.FileSystem, name string) {
	t.Helper()

	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	require.NoError(t, err)

	encoded := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	require.NoError(t, fs.WriteFile(fileSystem, keyDir+"/"+name, encoded, 0o644))
}

func TestGetPrivateKeysIgnoresPublicKeys(t *testing.T) {
	fileSystem := newMemoryFS(t)

	require.NoError(t, WritePrivateKey(fileSystem, keyDir))
	writePublicKey(t, fileSystem, "1755808974-public-key.pem")

	keys, err := GetPrivateKeys(fileSystem, keyDir)
	require.NoError(t, err)
	require.NotNil(t, keys)
	assert.Len(t, *keys, 1, "only the private key should be loaded")
	// Bytes returns the private scalar, and fails on anything that is not a
	// usable private key. It replaces reading the deprecated PrivateKey.D.
	secret, err := (*keys)[0].Bytes()
	require.NoError(t, err, "the loaded key must be a real private key")
	assert.NotEmpty(t, secret)
}

func TestWritePrivateKeyWritesAP256Key(t *testing.T) {
	fileSystem := newMemoryFS(t)

	require.NoError(t, WritePrivateKey(fileSystem, keyDir))

	keys, err := GetPrivateKeys(fileSystem, keyDir)
	require.NoError(t, err)
	require.Len(t, *keys, 1)
	assert.Equal(t, elliptic.P256(), (*keys)[0].Curve, "P-256 keys sign with ES256")
}

func TestGetPrivateKeysFailsWhenNoneAreReadable(t *testing.T) {
	fileSystem := newMemoryFS(t)
	writePublicKey(t, fileSystem, "1755808974-public-key.pem")

	_, err := GetPrivateKeys(fileSystem, keyDir)
	assert.Error(t, err)
}

// A fresh deployment holds fewer keys than the retention count, which must not
// panic the replacer.
func TestRemoveOldKeysWithFewerKeysThanKept(t *testing.T) {
	fileSystem := newMemoryFS(t)
	require.NoError(t, WritePrivateKey(fileSystem, keyDir))

	require.NotPanics(t, func() {
		assert.NoError(t, RemoveOldKeys(fileSystem, 3, keyDir))
	})

	keys, err := GetPrivateKeys(fileSystem, keyDir)
	require.NoError(t, err)
	assert.Len(t, *keys, 1, "the only key must survive")
}

func TestNewestKeyWrittenWithoutKeys(t *testing.T) {
	fileSystem := newMemoryFS(t)

	_, ok := NewestKeyWritten(fileSystem, keyDir)
	assert.False(t, ok)
}

func TestGetKeysCarriesWriteTimes(t *testing.T) {
	fileSystem := newMemoryFS(t)
	require.NoError(t, WritePrivateKey(fileSystem, keyDir))

	keys, err := GetKeys(fileSystem, keyDir)
	require.NoError(t, err)
	require.Len(t, keys, 1)

	written, ok := NewestKeyWritten(fileSystem, keyDir)
	require.True(t, ok)
	assert.Equal(t, written, keys[0].Written)
	assert.WithinDuration(t, time.Now(), written, time.Minute)
}
