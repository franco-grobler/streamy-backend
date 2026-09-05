package api

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/franco-grobler/streamy-backend/internal/auth"
	sharedapi "github.com/franco-grobler/streamy-backend/pkg/api"
)

// NewHandler builds the HTTP handler for the auth service.
//
// Requests are validated against the OpenAPI specification before they reach a
// handler, so the handlers can trust that required fields are present and
// within their documented bounds.
func NewHandler(server StrictServerInterface) (http.Handler, error) {
	spec, err := GetSwagger()
	if err != nil {
		return nil, fmt.Errorf("failed to load the OpenAPI specification: %w", err)
	}

	// The spec declares no servers, and matching against one would reject
	// requests based on the host they arrived on.
	spec.Servers = nil

	validator, err := sharedapi.NewRequestValidator(spec, sharedapi.StructuredErrorHandler)
	if err != nil {
		return nil, err
	}

	strict := NewStrictHandlerWithOptions(
		server,
		nil,
		StrictHTTPServerOptions{
			RequestErrorHandlerFunc:  requestErrorHandler,
			ResponseErrorHandlerFunc: responseErrorHandler,
		},
	)

	return HandlerWithOptions(
		strict,
		StdHTTPServerOptions{
			Middlewares: []MiddlewareFunc{validator},
		},
	), nil
}

// requestErrorHandler reports a body that could not be decoded. The validator
// ahead of it has already rejected anything that does not match the schema, so
// this covers malformed JSON only.
func requestErrorHandler(w http.ResponseWriter, _ *http.Request, _ error) {
	writeError(w, http.StatusBadRequest, "the request body could not be decoded")
}

// responseErrorHandler reports a failure inside a handler. The underlying error
// is logged rather than returned, so that database and key material details do
// not reach the client.
func responseErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	auth.Logger.ErrorContext(r.Context(), "request failed", "error", err)
	writeError(w, http.StatusInternalServerError, "an unexpected error occurred")
}

// writeError renders a message using the Error schema from the specification.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(Error{Message: message}); err != nil {
		auth.Logger.Error("failed to encode error response", "error", err)
	}
}
