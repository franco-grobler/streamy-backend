package jwt

import "errors"

var _ error = (*ParseError)(nil)

// ParseError is returned when a token cannot be parsed into valid claims.
type ParseError struct{}

// Error implements error.
func (p *ParseError) Error() string {
	return "failed to parse JWT token"
}

// Errors returned when keys or claims are not usable.
var (
	// ErrUnsupportedCurve is returned for an EC key on a curve with no
	// corresponding JWS algorithm.
	ErrUnsupportedCurve = errors.New("unsupported elliptic curve")
	// ErrNoKeys is returned when a key set holds no keys, leaving nothing to
	// sign or verify with.
	ErrNoKeys = errors.New("no keys available")
	// ErrUnknownKeyID is returned when a token names a key the service does
	// not hold.
	ErrUnknownKeyID = errors.New("token signed with an unknown key")
)
