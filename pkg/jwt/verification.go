package jwt

import (
	"crypto/ecdsa"
	"fmt"

	"github.com/golang-jwt/jwt/v5"
)

// VerificationKeySet is a set of JWT verification keys.
// Alias for jwt.VerificationKeySet.
type VerificationKeySet = jwt.VerificationKeySet

// Keyfunc supplies the key a token should be verified against.
// Alias for jwt.Keyfunc.
type Keyfunc = jwt.Keyfunc

// validMethods lists the algorithms a token is allowed to be signed with.
// Anything else is rejected before the signature is even checked, which is
// what stops an attacker downgrading a token to "none".
var validMethods = []string{
	jwt.SigningMethodES256.Alg(),
	jwt.SigningMethodES384.Alg(),
	jwt.SigningMethodES512.Alg(),
}

// NewVerificationKeySet creates a new JWT VerificationKeySet from a slice of ECDSA private keys.
func NewVerificationKeySet(
	privateKeys *[]ecdsa.PrivateKey,
) (*VerificationKeySet, error) {
	if privateKeys == nil || len(*privateKeys) == 0 {
		return nil, ErrNoKeys
	}

	publicKeys := make([]jwt.VerificationKey, len(*privateKeys))
	for i := range *privateKeys {
		publicKeys[i] = &(*privateKeys)[i].PublicKey
	}

	return &VerificationKeySet{Keys: publicKeys}, nil
}

// NewKeyfunc builds a jwt.Keyfunc over a set of private keys.
//
// When a token names a key through its "kid" header, only that key is offered,
// so a token cannot be verified against a key it was not signed with. Tokens
// without a "kid" fall back to the whole set, which keeps tokens issued before
// key IDs were emitted verifiable until they expire.
func NewKeyfunc(privateKeys *[]ecdsa.PrivateKey) (Keyfunc, error) {
	keySet, err := NewVerificationKeySet(privateKeys)
	if err != nil {
		return nil, err
	}

	byKeyID := make(map[string]jwt.VerificationKey, len(*privateKeys))
	for i := range *privateKeys {
		publicKey := &(*privateKeys)[i].PublicKey
		keyID, err := KeyID(publicKey)
		if err != nil {
			// A key on an unsupported curve cannot have signed one of our
			// tokens, so it is simply not addressable by ID.
			continue
		}
		byKeyID[keyID] = publicKey
	}

	return func(token *jwt.Token) (any, error) {
		keyID, ok := token.Header["kid"].(string)
		if !ok || keyID == "" {
			return *keySet, nil
		}

		key, found := byKeyID[keyID]
		if !found {
			return nil, fmt.Errorf("%w: %s", ErrUnknownKeyID, keyID)
		}

		return key, nil
	}, nil
}

// VerifyToken parses and validates a token, returning its claims.
func VerifyToken(token string, keyFunc Keyfunc) (*Claims, error) {
	jwtToken, err := jwt.ParseWithClaims(
		token,
		&Claims{},
		keyFunc,
		jwt.WithValidMethods(validMethods),
	)
	if err != nil {
		return nil, err
	}
	jwtClaims, ok := jwtToken.Claims.(*Claims)
	if !ok || !jwtToken.Valid {
		return nil, &ParseError{}
	}
	return jwtClaims, nil
}
