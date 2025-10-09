package httperrors

var _ HTTPError = (*ValidationError)(nil)

// ValidationError represents a validation error with field-specific messages.
type ValidationError struct {
	BaseHTTPError
	Fields map[string]string `json:"fields"`
}

// Error implements HTTPError.
func (v *ValidationError) Error() string {
	return "bad request"
}

// StatusCode implements HTTPError.
func (v *ValidationError) StatusCode() int {
	return 400
}
