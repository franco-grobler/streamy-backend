package jwt

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Franco-from-Owlish/streamy-backend/internal/auth"
	"github.com/Franco-from-Owlish/streamy-backend/pkg/fs"
	"github.com/Franco-from-Owlish/streamy-backend/pkg/utils"
)

// KeyFileSuffix defines the suffix for key files.
const KeyFileSuffix = "key.pem"

// ListKeyFiles lists all pem files in the specified directory.
// Files are sorted by modification time, with the most recent first.
func ListKeyFiles(fileSystem fs.FileSystem, keyPath string) ([]os.FileInfo, error) {
	files, err := fs.ReadDir(fileSystem, keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory %s: %w", keyPath, err)
	}

	utils.FilterSlice(files, func(file os.FileInfo) bool {
		return !file.IsDir() && strings.HasSuffix(file.Name(), KeyFileSuffix)
	})

	sort.Slice(files, func(i, j int) bool {
		return files[i].ModTime().After(files[j].ModTime())
	})

	return files, nil
}

// RemoveOldKeys removes old key files, keeping only the specified number of most recent keys.
func RemoveOldKeys(fileSystem fs.FileSystem, keep int, keyPath string) error {
	files, err := ListKeyFiles(fileSystem, keyPath)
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

// ReadPrivateKeyFromFile parses a pem file to a ECDSA private key.
func ReadPrivateKeyFromFile(
	fileSystem fs.FileSystem,
	keyPath string,
) (ecdsa.PrivateKey, error) {
	keyBytes, err := fs.ReadFile(fileSystem, keyPath)
	if err != nil {
		return ecdsa.PrivateKey{}, fmt.Errorf("error reading key file: %w", err)
	}

	block, _ := pem.Decode(keyBytes)
	if block == nil ||
		block.Type != "EC PRIVATE KEY" { // Or "ECDSA PRIVATE KEY" depending on how it was generated
		return ecdsa.PrivateKey{}, fmt.Errorf("failed to decode PEM block: %w", err)
	}

	privateKey, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return ecdsa.PrivateKey{}, fmt.Errorf("error parsing ECDSA private key: %w", err)
	}

	return *privateKey, nil
}

// GetPrivateKeys parses all pem files in the key path as ECDSA private keys.
func GetPrivateKeys(
	fileSystem fs.FileSystem,
	keyPath string,
) ([]ecdsa.PrivateKey, error) {
	files, err := ListKeyFiles(fileSystem, keyPath)
	if err != nil {
		return []ecdsa.PrivateKey{}, fmt.Errorf("failed to list key files: %w", err)
	}
	if len(files) == 0 {
		return []ecdsa.PrivateKey{}, fmt.Errorf("no key files found in directory: %s", keyPath)
	}

	privateKeys := make([]ecdsa.PrivateKey, len(files))
	var readErrs error
	for fileIndex, file := range files {
		privateKey, err := ReadPrivateKeyFromFile(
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
