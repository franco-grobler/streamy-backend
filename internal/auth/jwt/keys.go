package jwt

import (
	"fmt"
	"strings"
	"time"

	"github.com/Franco-from-Owlish/streamy-backend/pkg/fs"
)

// KeyFileSuffix defines the suffix for key files.
const KeyFileSuffix = "key.pem"

// ListKeyFiles lists all pem files in the specified directory.
func ListKeyFiles(fileSystem fs.FileSystem, keyPath string) ([]string, error) {
	files, err := fs.ReadDir(fileSystem, keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory %s: %w", keyPath, err)
	}

	var keyFiles []string

	for _, file := range files {
		if !file.IsDir() && strings.HasSuffix(file.Name(), KeyFileSuffix) {
			keyFiles = append(keyFiles, file.Name())
		}
	}

	return keyFiles, nil
}

// ReadLatestKeyPair return latest keypair.
func ReadLatestKeyPair(
	fileSystem fs.FileSystem,
	keyPath string,
) (string, string, error) {
	privateKeyFileName := generateFileName(keyPath, time.Now(), "private")
	publicKeyFileName := generateFileName(keyPath, time.Now(), "public")

	// Check if the private key file exists
	if exists, _ := fs.Exists(fileSystem, privateKeyFileName); !exists {
		return "", "", fmt.Errorf(
			"private key file does not exist: %s",
			privateKeyFileName,
		)
	}

	// Check if the public key file exists
	if exists, _ := fs.Exists(fileSystem, publicKeyFileName); !exists {
		return "", "", fmt.Errorf(
			"public key file does not exist: %s",
			publicKeyFileName,
		)
	}

	return privateKeyFileName, publicKeyFileName, nil
}
