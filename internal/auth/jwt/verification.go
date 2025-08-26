package jwt

import (
	"crypto/ecdsa"

	"github.com/golang-jwt/jwt/v5"
)

// NewVerificationKeySet creates a new JWT VerificationKeySet from a slice of ECDSA private keys.
func NewVerificationKeySet(
	privateKeys []ecdsa.PrivateKey,
) (*jwt.VerificationKeySet, error) {
	publicKeys := make([]jwt.VerificationKey, len(privateKeys))
	for i, privateKey := range privateKeys {
		publicKeys[i] = privateKey.PublicKey
	}

	return &jwt.VerificationKeySet{Keys: publicKeys}, nil
}
