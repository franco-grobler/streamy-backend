package api

import "github.com/franco-grobler/go-api-gen/runtime/apierr"

// The details of the problems the handlers raise. They are constants so the
// tests can hold the responses to them.
const (
	// detailInvalidCredentials is the same for an unknown username and a
	// wrong password, so the response cannot be used to tell which usernames
	// exist.
	detailInvalidCredentials = "invalid credentials"

	// detailInvalidRefreshToken covers a refresh token that is expired,
	// malformed, signed by an unknown key, names a user who no longer exists,
	// or is not a refresh token at all.
	detailInvalidRefreshToken = "invalid refresh token"

	// detailKeySetUnavailable is the one 500 whose detail is safe to show:
	// it says what failed without saying why.
	detailKeySetUnavailable = "the key set is unavailable"

	// detailWrongPassword refuses an account deletion whose password is not
	// the account's. It is a 403, not a 401: the token is valid, and a 401
	// would tell a client to sign in again rather than to retype it.
	detailWrongPassword = "the password is incorrect"
)

// Each problem is built per request rather than shared, because rendering one
// stamps it with the request's path.

func invalidCredentials() *apierr.Problem {
	return apierr.Unauthorized(detailInvalidCredentials) //nolint:misspell // apierr's name
}

func invalidRefreshToken() *apierr.Problem {
	return apierr.Unauthorized(detailInvalidRefreshToken) //nolint:misspell // apierr's name
}

func wrongPassword() *apierr.Problem {
	return apierr.Forbidden(detailWrongPassword)
}

func keySetUnavailable() *apierr.Problem {
	return apierr.Internal().WithDetail(detailKeySetUnavailable)
}
