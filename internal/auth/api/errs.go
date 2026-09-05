package api

import "errors"

// ErrInvalidCredentials is returned when a username is unknown or its password
// does not match. It is deliberately the same error for both cases so the
// response cannot be used to tell which usernames exist.
var ErrInvalidCredentials = errors.New("invalid credentials")

// ErrInvalidRefreshToken is returned when a refresh token is expired,
// malformed, signed by an unknown key, or is not a refresh token at all.
var ErrInvalidRefreshToken = errors.New("invalid refresh token")
