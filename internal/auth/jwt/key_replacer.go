package jwt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"path"
	"time"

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
