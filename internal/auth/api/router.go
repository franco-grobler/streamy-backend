package api

import (
	"net/http"

	"github.com/franco-grobler/streamy-backend/internal/auth"
)

// NewHandler builds the HTTP handler for the auth service. authenticator
// identifies the caller of the one endpoint that needs a token, account
// deletion; the others are how a caller gets a token in the first place.
//
// The generated server decodes and validates each request against the
// specification before it reaches a handler, so the handlers can trust that
// required fields are present and within their documented bounds. Every
// failure leaves as an RFC 9457 problem document; an unexpected error becomes
// a 500 whose cause is logged through the module's logger rather than sent.
func NewHandler(handler Handler, authenticator Authenticator) http.Handler {
	errorOptions := DefaultErrorOptions()
	errorOptions.Logger = auth.Logger

	return NewServer(handler, authenticator, WithErrorOptions(errorOptions))
}
