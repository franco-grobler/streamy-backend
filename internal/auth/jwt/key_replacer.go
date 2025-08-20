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
		fmt.Sprintf("%s/%d-%s-%s",
			basePath,
			timestamp.Unix(),
			identifier,
			KeyFileSuffix,
		))
}

// WriteKeyPair Generates and writes a time stamped ECDSA
// keypair to configured folder.
func WriteKeyPair(fileSystem fs.FileSystem, keyPath string) error {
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

	publicKey := &privateKey.PublicKey

	// Encode public key to PEM format
	publicKeyBytes, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		return fmt.Errorf("failed to marshal public key: %w", err)
	}

	publicKeyPem := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: publicKeyBytes,
	})

	currentTime := time.Now()
	privateKeyFileName := generateFileName(keyPath, currentTime, "private")
	publicKeyFileName := generateFileName(keyPath, currentTime, "public")

	if err := fs.WriteFile(
		fileSystem,
		privateKeyFileName,
		privateKeyPem,
		0o644,
	); err != nil {
		return fmt.Errorf("failed to write private key to file: %w", err)
	}

	if err := fs.WriteFile(
		fileSystem,
		publicKeyFileName,
		publicKeyPem,
		0o644,
	); err != nil {
		return fmt.Errorf("failed to write public key to file: %w", err)
	}

	return nil
}
