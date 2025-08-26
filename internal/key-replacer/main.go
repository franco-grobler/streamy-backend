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

	"github.com/Franco-from-Owlish/streamy-backend/internal/auth"
	"github.com/Franco-from-Owlish/streamy-backend/pkg/fs"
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
	curve := elliptic.P521()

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

	currentTime := time.Now()
	privateKeyFileName := generateFileName(keyPath, currentTime, "private")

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

// GetPrivateKeys parses all pem files in the key path as ECDSA private keys.
func GetPrivateKeys(
	fileSystem fs.FileSystem,
	keyPath string,
) ([]ecdsa.PrivateKey, error) {
	files, err := listKeyFiles(fileSystem, keyPath)
	if err != nil {
		return []ecdsa.PrivateKey{}, fmt.Errorf("failed to list key files: %w", err)
	}
	if len(files) == 0 {
		return []ecdsa.PrivateKey{}, fmt.Errorf("no key files found in directory: %s", keyPath)
	}

	privateKeys := make([]ecdsa.PrivateKey, len(files))
	var readErrs error
	for fileIndex, file := range files {
		privateKey, err := readPrivateKeyFromFile(
			fileSystem,
			filepath.Join(keyPath, file.Name()),
		)
		if err != nil {
			readErrs = errors.Join(readErrs, err)
		}
		privateKeys[fileIndex] = privateKey

	}

	return privateKeys, readErrs
}

// RemoveOldKeys removes old key files, keeping only the specified number of most recent keys.
func RemoveOldKeys(fileSystem fs.FileSystem, keep int, keyPath string) error {
	files, err := listKeyFiles(fileSystem, keyPath)
	if err != nil {
		auth.Logger.Error("failed to list key files", "error", err)
	}

	// only keep enough keys for one interval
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
