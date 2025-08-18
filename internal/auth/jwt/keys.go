package jwt

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/afero"
)

const KeyFileSuffix = "key.pem"

// ListKeyFiles lists all pem files in the specified directory.
func ListKeyFiles(fs afero.Fs, keyPath string) ([]string, error) {
	files, err := afero.ReadDir(fs, keyPath)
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
	fs afero.Fs,
	keyPath string,
) (string, string, error) {
	privateKeyFileName := generateFileName(keyPath, time.Now(), "private")
	publicKeyFileName := generateFileName(keyPath, time.Now(), "public")

	// Check if the private key file exists
	if exists, _ := afero.Exists(fs, privateKeyFileName); !exists {
		return "", "", fmt.Errorf(
			"private key file does not exist: %s",
			privateKeyFileName,
		)
	}

	// Check if the public key file exists
	if exists, _ := afero.Exists(fs, publicKeyFileName); !exists {
		return "", "", fmt.Errorf(
			"public key file does not exist: %s",
			publicKeyFileName,
		)
	}

	return privateKeyFileName, publicKeyFileName, nil
}
