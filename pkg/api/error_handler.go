package api

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
)

// StructuredErrorResponse defines the final JSON output for our errors.
type StructuredErrorResponse struct {
	Message string              `json:"message"`
	Fields  map[string][]string `json:"fields"`
}

// StructuredErrorHandler creates the specific JSON error schema you requested.
func StructuredErrorHandler(w http.ResponseWriter, _ *http.Request, err error) {
	fieldErrors := make(map[string][]string)

	reqErr, ok := err.(*openapi3filter.RequestError)
	if !ok {
		// Handle non-validation errors
		http.Error(w, fmt.Sprintf("Non-validation error: %s", err), http.StatusInternalServerError)
		return
	}

	multi, ok := reqErr.Err.(*openapi3.MultiError)
	if !ok {
		// Handle validation errors that aren't multierrors
		response := StructuredErrorResponse{
			Message: "A validation error occurred.",
			Fields:  nil,
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		err := json.NewEncoder(w).Encode(response)
		if err != nil {
			return
		}
		return
	}

	// Iterate over each individual validation error to build the 'fields' map
	for _, e := range *multi {
		validationErr, ok := e.(*openapi3filter.RequestError)
		if !ok {
			continue
		}

		fieldName := strings.TrimPrefix(validationErr.Parameter.Name, "body.")
		fieldErrors[fieldName] = append(fieldErrors[fieldName], validationErr.Reason)
	}

	// Create the final response struct
	response := StructuredErrorResponse{
		Message: "Validation failed due to invalid fields.",
		Fields:  fieldErrors,
	}

	// If we didn't parse any specific field errors from the multierror,
	// fall back to a generic bad request message.
	if len(fieldErrors) == 0 {
		http.Error(w, fmt.Sprintf("Bad request: %s", err), http.StatusBadRequest)
		return
	}

	// Send the response
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Failed to encode error response: %v", err)
	}
}
