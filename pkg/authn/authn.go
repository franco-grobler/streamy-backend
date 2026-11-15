// Package authn identifies the caller of every module's API.
//
// Each module's generated server takes an Authenticator whose BearerAuth
// method receives the token from the Authorization header. Authenticator is
// that method for all of them: it verifies the token offline against the key
// set auth publishes, so no module calls auth on the request path, and places
// the Caller in the context the handler receives.
//
// What a caller may do is not decided here. Authorisation stays in the
// handler, next to the data it is about.
package authn

import (
	"context"
	"errors"
	"net/http"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"

	"github.com/franco-grobler/streamy-backend/pkg/jwt"
)

// Verifier checks a token's signature and registered claims. auth's
// JwtService satisfies it in the monolith, where the keys are on disk; JWKS,
// over the key set auth publishes, satisfies it in micro-services.
type Verifier interface {
	VerifyToken(token string) (*jwt.Claims, error)
}

// Caller is who made a request.
type Caller struct {
	// UserID is the public UUID of the caller's credential in auth, which is
	// also the key users holds their profile under.
	UserID uuid.UUID
	// Methods are how the caller authenticated, per RFC 8176.
	Methods []jwt.AuthenticationMethod
}

type callerKey struct{}

// WithCaller returns ctx carrying c. Tests and in-process callers use it to
// act as a user without minting a token.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// FromContext returns the caller, if the request presented a valid token.
// Endpoints whose authentication is optional use the second result to tell
// an anonymous viewer from a signed-in one.
func FromContext(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}

// Require returns the caller, or the 401 to return when there is none. The
// generated server already refuses anonymous requests to endpoints that
// require a token, so this only fails where a handler has been reached on an
// optional-auth endpoint and needs a user after all.
func Require(ctx context.Context) (Caller, error) {
	c, ok := FromContext(ctx)
	if !ok {
		//nolint:misspell // The runtime's name.
		problem := apierr.Unauthorized("this action needs a signed-in user")

		return Caller{}, problem.WithHeader("WWW-Authenticate", `Bearer realm="streamy"`)
	}

	return c, nil
}

// Authenticator implements the BearerAuth method of every generated server.
type Authenticator struct {
	verifier Verifier
	issuer   string
}

// New returns an Authenticator accepting access tokens from issuer.
func New(verifier Verifier, issuer string) *Authenticator {
	return &Authenticator{verifier: verifier, issuer: issuer}
}

// BearerAuth verifies an access token and identifies its holder.
//
// A refresh token is refused even though its signature is valid: it is only
// for exchanging at auth, and accepting it here would let a long-lived
// credential do the work of a short-lived one.
func (a *Authenticator) BearerAuth(
	ctx context.Context,
	_ *http.Request,
	token string,
) (context.Context, error) {
	claims, err := a.verifier.VerifyToken(token)
	if errors.Is(err, ErrKeysUnavailable) {
		return nil, apierr.New(http.StatusServiceUnavailable, "service_unavailable",
			"Service unavailable").
			WithDetail("tokens cannot be verified right now; retry shortly").
			WithHeader("Retry-After", "5")
	}
	if err != nil {
		return nil, unauthorised("the token is invalid or has expired")
	}

	if claims.Type != jwt.Access {
		return nil, unauthorised("only an access token is accepted here")
	}

	if a.issuer != "" && claims.Issuer != a.issuer {
		return nil, unauthorised("the token was not issued by this platform")
	}

	userID, err := uuid.Parse(claims.Subject)
	if err != nil {
		return nil, unauthorised("the token does not identify a user")
	}

	return WithCaller(ctx, Caller{UserID: userID, Methods: claims.Method}), nil
}

func unauthorised(detail string) error {
	return apierr.Unauthorized("%s", detail). //nolint:misspell // The runtime's name.
							WithHeader("WWW-Authenticate", `Bearer realm="streamy", error="invalid_token"`)
}
