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
	// Request validation with MultiError enabled reports every problem at
	// once, and returns the collection itself rather than wrapping it.
	if multi, ok := asMultiError(err); ok {
		fieldErrors := make(map[string][]string)
		collectFieldErrors(multi, fieldErrors)
		writeValidationResponse(w, fieldErrors)
		return
	}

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
	fieldErrors := make(map[string][]string)
	collectFieldErrors(*multi, fieldErrors)

	// If we didn't parse any specific field errors from the multierror,
	// fall back to a generic bad request message.
	if len(fieldErrors) == 0 {
		http.Error(w, fmt.Sprintf("Bad request: %s", err), http.StatusBadRequest)
		return
	}

	writeValidationResponse(w, fieldErrors)
}

// asMultiError reports whether an error is a MultiError, by value or pointer.
func asMultiError(err error) (openapi3.MultiError, bool) {
	switch typed := err.(type) {
	case openapi3.MultiError:
		return typed, true
	case *openapi3.MultiError:
		return *typed, true
	default:
		return nil, false
	}
}

// collectFieldErrors walks a validation error tree and records each problem
// against the field it belongs to. Errors that name no field are skipped, so
// that the caller can tell whether anything usable was found.
func collectFieldErrors(errs openapi3.MultiError, fieldErrors map[string][]string) {
	for _, err := range errs {
		switch typed := err.(type) {
		case openapi3.MultiError:
			collectFieldErrors(typed, fieldErrors)
		case *openapi3.MultiError:
			collectFieldErrors(*typed, fieldErrors)
		case *openapi3filter.RequestError:
			// A parameter error names its field directly. A body error does
			// not, and carries the schema failures underneath instead.
			if typed.Parameter != nil {
				fieldName := strings.TrimPrefix(typed.Parameter.Name, "body.")
				fieldErrors[fieldName] = append(fieldErrors[fieldName], typed.Reason)
				continue
			}
			if nested, ok := asMultiError(typed.Err); ok {
				collectFieldErrors(nested, fieldErrors)
				continue
			}
			if schemaErr, ok := typed.Err.(*openapi3.SchemaError); ok {
				recordSchemaError(schemaErr, fieldErrors)
			}
		case *openapi3.SchemaError:
			recordSchemaError(typed, fieldErrors)
		}
	}
}

// recordSchemaError files a schema failure under the body field it refers to.
func recordSchemaError(err *openapi3.SchemaError, fieldErrors map[string][]string) {
	fieldName := strings.Join(err.JSONPointer(), ".")
	if fieldName == "" {
		// A failure on the body as a whole, such as a missing required field,
		// has no path of its own.
		fieldName = "body"
	}

	reason := err.Reason
	if reason == "" {
		reason = err.Error()
	}

	fieldErrors[fieldName] = append(fieldErrors[fieldName], reason)
}

// writeValidationResponse renders the collected field errors as a 400.
func writeValidationResponse(w http.ResponseWriter, fieldErrors map[string][]string) {
	response := StructuredErrorResponse{
		Message: "Validation failed due to invalid fields.",
		Fields:  fieldErrors,
	}

	if len(fieldErrors) == 0 {
		response.Message = "A validation error occurred."
		response.Fields = nil
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Failed to encode error response: %v", err)
	}
}
