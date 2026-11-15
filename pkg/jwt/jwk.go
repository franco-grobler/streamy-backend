package jwt

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/golang-jwt/jwt/v5"
)

// JSONWebKey is an ECDSA public key in the JWK representation of RFC 7517.
type JSONWebKey struct {
	KeyType   string `json:"kty"`
	Curve     string `json:"crv"`
	X         string `json:"x"`
	Y         string `json:"y"`
	KeyID     string `json:"kid"`
	Use       string `json:"use"`
	Algorithm string `json:"alg"`
}

// curveName maps an elliptic curve onto its JWK "crv" name.
// Only the curves the signing methods below support are listed.
func curveName(curve elliptic.Curve) (string, error) {
	switch curve {
	case elliptic.P256():
		return "P-256", nil
	case elliptic.P384():
		return "P-384", nil
	case elliptic.P521():
		return "P-521", nil
	default:
		return "", fmt.Errorf("%w: %s", ErrUnsupportedCurve, curve.Params().Name)
	}
}

// SigningMethodFor returns the ECDSA signing method matching the key's curve.
// The curve dictates the algorithm, so a P-521 key is always signed with ES512
// rather than the ES256 that a smaller key would use.
func SigningMethodFor(curve elliptic.Curve) (*jwt.SigningMethodECDSA, error) {
	switch curve {
	case elliptic.P256():
		return jwt.SigningMethodES256, nil
	case elliptic.P384():
		return jwt.SigningMethodES384, nil
	case elliptic.P521():
		return jwt.SigningMethodES512, nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedCurve, curve.Params().Name)
	}
}

// coordinates encodes a public key's EC point as the pair of fixed width
// base64url strings that RFC 7518 section 6.2.1.2 requires.
//
// PublicKey.Bytes gives the uncompressed SEC 1 encoding: a 0x04 marker byte
// followed by the two coordinates, each already padded to the curve's width.
// Reading them from there avoids the deprecated PublicKey.X and PublicKey.Y,
// which expose the key as big.Int values.
func coordinates(publicKey *ecdsa.PublicKey) (string, string, error) {
	point, err := publicKey.Bytes()
	if err != nil {
		return "", "", fmt.Errorf("failed to encode the public key: %w", err)
	}

	size := (publicKey.Curve.Params().BitSize + 7) / 8

	return base64.RawURLEncoding.EncodeToString(point[1 : 1+size]),
		base64.RawURLEncoding.EncodeToString(point[1+size:]),
		nil
}

// KeyID derives a stable key ID from a public key, using the JWK thumbprint
// of RFC 7638. The same key always yields the same ID, so tokens signed
// before a restart still resolve to their key afterwards.
func KeyID(publicKey *ecdsa.PublicKey) (string, error) {
	crv, err := curveName(publicKey.Curve)
	if err != nil {
		return "", err
	}

	x, y, err := coordinates(publicKey)
	if err != nil {
		return "", err
	}

	// The thumbprint is taken over the required members only, in lexicographic
	// order, with no whitespace.
	thumbprintInput, err := json.Marshal(map[string]string{
		"crv": crv,
		"kty": "EC",
		"x":   x,
		"y":   y,
	})
	if err != nil {
		return "", fmt.Errorf("failed to marshal thumbprint input: %w", err)
	}

	digest := sha256.Sum256(thumbprintInput)
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

// NewJSONWebKey converts an ECDSA public key into its JWK representation.
func NewJSONWebKey(publicKey *ecdsa.PublicKey) (*JSONWebKey, error) {
	crv, err := curveName(publicKey.Curve)
	if err != nil {
		return nil, err
	}

	method, err := SigningMethodFor(publicKey.Curve)
	if err != nil {
		return nil, err
	}

	keyID, err := KeyID(publicKey)
	if err != nil {
		return nil, err
	}

	x, y, err := coordinates(publicKey)
	if err != nil {
		return nil, err
	}

	return &JSONWebKey{
		KeyType:   "EC",
		Curve:     crv,
		X:         x,
		Y:         y,
		KeyID:     keyID,
		Use:       "sig",
		Algorithm: method.Alg(),
	}, nil
}

// NewJSONWebKeySet converts a slice of private keys into the public JWK set
// that clients use to verify tokens issued by this service.
func NewJSONWebKeySet(privateKeys *[]ecdsa.PrivateKey) ([]JSONWebKey, error) {
	if privateKeys == nil {
		return nil, ErrNoKeys
	}

	keys := make([]JSONWebKey, 0, len(*privateKeys))
	for index := range *privateKeys {
		key, err := NewJSONWebKey(&(*privateKeys)[index].PublicKey)
		if err != nil {
			return nil, err
		}
		keys = append(keys, *key)
	}

	return keys, nil
}

// ParseJSONWebKey returns the public key a JSON Web Key publishes: the
// inverse of NewJSONWebKey, for a service that verifies tokens against the
// key set auth publishes rather than the keys auth holds. Only the elliptic
// curve keys auth issues are accepted, and the point must lie on its curve.
func ParseJSONWebKey(key JSONWebKey) (*ecdsa.PublicKey, error) {
	if key.KeyType != "EC" {
		return nil, fmt.Errorf("%w: key type %q", ErrUnsupportedCurve, key.KeyType)
	}

	var curve elliptic.Curve
	switch key.Curve {
	case "P-256":
		curve = elliptic.P256()
	case "P-384":
		curve = elliptic.P384()
	case "P-521":
		curve = elliptic.P521()
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedCurve, key.Curve)
	}

	size := (curve.Params().BitSize + 7) / 8
	x, err := base64.RawURLEncoding.DecodeString(key.X)
	if err != nil || len(x) != size {
		return nil, fmt.Errorf("key %s: x is not a %d byte coordinate", key.KeyID, size)
	}
	y, err := base64.RawURLEncoding.DecodeString(key.Y)
	if err != nil || len(y) != size {
		return nil, fmt.Errorf("key %s: y is not a %d byte coordinate", key.KeyID, size)
	}

	point := make([]byte, 0, 1+2*size)
	point = append(point, 4) // uncompressed
	point = append(point, x...)
	point = append(point, y...)

	public, err := ecdsa.ParseUncompressedPublicKey(curve, point)
	if err != nil {
		return nil, fmt.Errorf("key %s: %w", key.KeyID, err)
	}

	return public, nil
}
