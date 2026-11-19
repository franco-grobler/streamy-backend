package keyreplacer

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"time"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	"github.com/franco-grobler/streamy-backend/pkg/fs"
)

// generateFileName Creates files names based on a timestamp and an identifier.
func generateFileName(
	basePath string,
	timestamp time.Time,
	identifier string,
) string {
	return path.Join(basePath,
		fmt.Sprintf("%d-%s-%s",
			timestamp.Unix(),
			identifier,
			KeyFileSuffix,
		))
}

// WritePrivateKey Generates and writes a time stamped ECDSA
// private key to configured folder.
func WritePrivateKey(fileSystem fs.FileSystem, keyPath string) error {
	// P-256, so tokens sign with ES256: Go verifies it about twenty times
	// faster than P-521, and every request that carries a token is verified.
	curve := elliptic.P256()

	// Generate a new ECDSA private key
	privateKey, errKeyGen := ecdsa.GenerateKey(curve, rand.Reader)
	if errKeyGen != nil || privateKey == nil {
		return fmt.Errorf("failed to generate ECDSA private key: %w", errKeyGen)
	}

	// Encode private key to PEM format
	privateKeyBytes, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return fmt.Errorf("failed to marshal private key: %w", err)
	}

	privateKeyPem := pem.EncodeToMemory(&pem.Block{
		Type:  "EC PRIVATE KEY",
		Bytes: privateKeyBytes,
	})

	// The directory is usually a fresh volume on first start; without this the
	// write fails and the service that needs the key cannot start.
	if err := fileSystem.MkdirAll(keyPath, 0o700); err != nil {
		return fmt.Errorf("failed to create key directory: %w", err)
	}

	currentTime := time.Now()
	privateKeyFileName := generateFileName(keyPath, currentTime, PrivateKeyIdentifier)

	if err := fs.WriteFile(
		fileSystem,
		privateKeyFileName,
		privateKeyPem,
		0o644,
	); err != nil {
		return fmt.Errorf("failed to write private key to file: %w", err)
	}

	return nil
}

// Key is a private key and the time the replacer wrote it.
type Key struct {
	PrivateKey ecdsa.PrivateKey
	Written    time.Time
}

// GetKeys parses all pem files in the key path as ECDSA private keys, newest
// first, each with the time it was written.
func GetKeys(fileSystem fs.FileSystem, keyPath string) ([]Key, error) {
	files, err := listKeyFiles(fileSystem, keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to list key files: %w", err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no key files found in directory: %s", keyPath)
	}

	keys := make([]Key, 0, len(files))
	var readErrs error
	for _, file := range files {
		privateKey, err := readPrivateKeyFromFile(
			fileSystem,
			filepath.Join(keyPath, file.Name()),
		)
		if err != nil {
			// One unreadable file should not take the whole key set with it;
			// the remaining keys are still perfectly usable.
			readErrs = errors.Join(readErrs, err)
			continue
		}
		keys = append(keys, Key{PrivateKey: privateKey, Written: file.ModTime()})
	}

	if len(keys) == 0 {
		return nil, fmt.Errorf("no readable key files in directory %s: %w", keyPath, readErrs)
	}

	return keys, nil
}

// GetPrivateKeys parses all pem files in the key path as ECDSA private keys,
// newest first.
func GetPrivateKeys(
	fileSystem fs.FileSystem,
	keyPath string,
) (*[]ecdsa.PrivateKey, error) {
	keys, err := GetKeys(fileSystem, keyPath)
	if err != nil {
		return nil, err
	}

	privateKeys := make([]ecdsa.PrivateKey, len(keys))
	for i, key := range keys {
		privateKeys[i] = key.PrivateKey
	}

	return &privateKeys, nil
}

// NewestKeyWritten returns when the newest key in the key path was written,
// and false when there is none.
func NewestKeyWritten(fileSystem fs.FileSystem, keyPath string) (time.Time, bool) {
	files, err := listKeyFiles(fileSystem, keyPath)
	if err != nil || len(files) == 0 {
		return time.Time{}, false
	}

	return files[0].ModTime(), true
}

// RemoveOldKeys removes old key files, keeping only the specified number of most recent keys.
func RemoveOldKeys(fileSystem fs.FileSystem, keep int, keyPath string) error {
	files, err := listKeyFiles(fileSystem, keyPath)
	if err != nil {
		auth.Logger.Error("failed to list key files", "error", err)
	}

	// only keep enough keys for one interval
	if len(files) <= keep {
		return nil
	}

	for _, file := range files[keep:] {
		if err := fs.Remove(
			fileSystem,
			filepath.Join(keyPath, file.Name()),
		); err != nil {
			auth.Logger.Error("failed to remove old key file",
				"file", file.Name(),
				"error", err,
			)
		}
	}

	return nil
}
