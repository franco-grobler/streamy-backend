package keyreplacer

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/franco-grobler/streamy-backend/pkg/fs"
	"github.com/franco-grobler/streamy-backend/pkg/utils"
)

// KeyFileSuffix defines the suffix for key files.
const KeyFileSuffix = "key.pem"

// PrivateKeyIdentifier marks a key file as holding a private key.
const PrivateKeyIdentifier = "private"

// privateKeyFileSuffix matches only private key files, so that a public key
// sitting in the same directory is never mistaken for a signing key.
const privateKeyFileSuffix = PrivateKeyIdentifier + "-" + KeyFileSuffix

// listKeyFiles lists all pem files in the specified directory.
// Files are sorted by modification time, with the most recent first.
func listKeyFiles(fileSystem fs.FileSystem, keyPath string) ([]os.FileInfo, error) {
	files, err := fs.ReadDir(fileSystem, keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory %s: %w", keyPath, err)
	}

	files = utils.FilterSlice(files, func(file os.FileInfo) bool {
		return !file.IsDir() && strings.HasSuffix(file.Name(), privateKeyFileSuffix)
	})

	sort.Slice(files, func(i, j int) bool {
		return files[i].ModTime().After(files[j].ModTime())
	})

	return files, nil
}

// readPrivateKeyFromFile parses a pem file to a ECDSA private key.
func readPrivateKeyFromFile(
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
		return ecdsa.PrivateKey{}, fmt.Errorf("failed to decode PEM block in %s", keyPath)
	}

	privateKey, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return ecdsa.PrivateKey{}, fmt.Errorf("error parsing ECDSA private key: %w", err)
	}

	return *privateKey, nil
}
