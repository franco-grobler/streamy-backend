package api

import (
	"fmt"
	"net/http"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"
)

// ErrorHandler renders a validation failure onto the response.
type ErrorHandler func(w http.ResponseWriter, r *http.Request, err error)

// NewRequestValidator builds middleware that validates incoming requests
// against an OpenAPI specification before they reach a handler.
//
// Requests that match no route in the specification are passed through
// untouched, leaving the router to produce its own 404 or 405.
func NewRequestValidator(
	spec *openapi3.T,
	errorHandler ErrorHandler,
) (func(http.Handler) http.Handler, error) {
	router, err := gorillamux.NewRouter(spec)
	if err != nil {
		return nil, fmt.Errorf("failed to build a router from the spec: %w", err)
	}

	if errorHandler == nil {
		errorHandler = StructuredErrorHandler
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			route, pathParams, err := router.FindRoute(r)
			if err != nil {
				if err == routers.ErrPathNotFound || err == routers.ErrMethodNotAllowed {
					next.ServeHTTP(w, r)
					return
				}
				errorHandler(w, r, err)
				return
			}

			input := &openapi3filter.RequestValidationInput{
				Request:    r,
				PathParams: pathParams,
				Route:      route,
				Options: &openapi3filter.Options{
					// Collect every problem with the request, so the client is
					// told about all of them at once rather than one per round
					// trip.
					MultiError: true,
					// Security is enforced by the handlers, not the spec.
					AuthenticationFunc: openapi3filter.NoopAuthenticationFunc,
				},
			}

			if err := openapi3filter.ValidateRequest(r.Context(), input); err != nil {
				errorHandler(w, r, err)
				return
			}

			next.ServeHTTP(w, r)
		})
	}, nil
}
