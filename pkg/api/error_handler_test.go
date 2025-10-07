package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/stretchr/testify/assert"
)

func TestStructuredErrorHandler_NonValidationError(t *testing.T) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", nil)
	err := errors.New("a generic error")

	StructuredErrorHandler(rr, req, err)

	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	assert.Equal(t, "Non-validation error: a generic error\n", rr.Body.String())
}

func TestStructuredErrorHandler_RequestErrorNotMultiError(t *testing.T) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", nil)
	err := &openapi3filter.RequestError{
		Err: errors.New("not a multi-error"),
	}

	StructuredErrorHandler(rr, req, err)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))

	var resp StructuredErrorResponse
	unmarshalErr := json.Unmarshal(rr.Body.Bytes(), &resp)
	assert.NoError(t, unmarshalErr)

	assert.Equal(t, "A validation error occurred.", resp.Message)
	assert.Nil(t, resp.Fields)
}

func TestStructuredErrorHandler_MultiErrorWithValidationErrors(t *testing.T) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", nil)

	multiErr := openapi3.MultiError{
		&openapi3filter.RequestError{
			Parameter: &openapi3.Parameter{Name: "body.username"},
			Reason:    "must be a string",
		},
		&openapi3filter.RequestError{
			Parameter: &openapi3.Parameter{Name: "body.password"},
			Reason:    "must be at least 12 characters",
		},
	}
	err := &openapi3filter.RequestError{
		Err: &multiErr,
	}

	StructuredErrorHandler(rr, req, err)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))

	var resp StructuredErrorResponse
	unmarshalErr := json.Unmarshal(rr.Body.Bytes(), &resp)
	assert.NoError(t, unmarshalErr)

	assert.Equal(t, "Validation failed due to invalid fields.", resp.Message)
	assert.NotNil(t, resp.Fields)
	assert.Equal(t, []string{"must be a string"}, resp.Fields["username"])
	assert.Equal(t, []string{"must be at least 12 characters"}, resp.Fields["password"])
}

func TestStructuredErrorHandler_MultiErrorWithNoParsableFieldErrors(t *testing.T) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", nil)

	multiErr := openapi3.MultiError{
		errors.New("some other error"),
	}
	err := &openapi3filter.RequestError{
		Err: &multiErr,
	}

	StructuredErrorHandler(rr, req, err)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "Bad request:")
}
