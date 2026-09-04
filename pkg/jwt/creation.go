package jwt

import (
	"crypto/ecdsa"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// NewClaims creates a new Claims object with sane defaults.
func NewClaims(
	subject, issuer string,
	audience jwt.ClaimStrings,
	method []AuthenticationMethod,
	tokenType TokenType,
	expiary time.Duration,
) *Claims {
	now := time.Now()
	claims := &Claims{
		Method: method,
		Type:   tokenType,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   subject,
			Issuer:    issuer,
			Audience:  audience,
			ExpiresAt: jwt.NewNumericDate(now.Add(expiary)),
			NotBefore: jwt.NewNumericDate(now),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}

	return claims
}

// CreateToken creates a new JWT token string from a Claims object and a private key.
// The signing algorithm follows the key's curve, and the key's thumbprint is
// published as the "kid" header so verifiers can pick the right key out of a set.
func CreateToken(claims *Claims, privateKey *ecdsa.PrivateKey) (string, error) {
	method, err := SigningMethodFor(privateKey.Curve)
	if err != nil {
		return "", err
	}

	keyID, err := KeyID(&privateKey.PublicKey)
	if err != nil {
		return "", err
	}

	token := jwt.NewWithClaims(method, claims)
	token.Header["kid"] = keyID

	return token.SignedString(privateKey)
}
