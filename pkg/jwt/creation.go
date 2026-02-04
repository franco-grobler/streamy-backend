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
func CreateToken(claims *Claims, privateKey *ecdsa.PrivateKey) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	return token.SignedString(privateKey)
}
