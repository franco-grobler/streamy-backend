package jwt

import (
	"crypto/ecdsa"

	"github.com/golang-jwt/jwt/v5"
)

// VerificationKeySet is a set of JWT verification keys.
// Alias for jwt.VerificationKeySet.
type VerificationKeySet = jwt.VerificationKeySet

// NewVerificationKeySet creates a new JWT VerificationKeySet from a slice of ECDSA private keys.
func NewVerificationKeySet(
	privateKeys *[]ecdsa.PrivateKey,
) (*VerificationKeySet, error) {
	publicKeys := make([]jwt.VerificationKey, len(*privateKeys))
	for i, privateKey := range *privateKeys {
		publicKeys[i] = privateKey.PublicKey
	}

	return &VerificationKeySet{Keys: publicKeys}, nil
}

func VerifyToken(token string, keyFunc jwt.Keyfunc) (*Claims, error) {
	jwtToken, err := jwt.ParseWithClaims(token, &Claims{}, keyFunc)
	if err != nil {
		return nil, err
	}
	jwtClaims, ok := jwtToken.Claims.(*Claims)
	if !ok || !jwtToken.Valid {
		return nil, ParseError{}
	}

	return nil, ParseError{}
}
