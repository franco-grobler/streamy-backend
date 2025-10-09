// Package httperrors provides a set of custom HTTP error types for use in web applications.
package httperrors

// HTTPError provides an interface for HTTP errors with a status code.
type HTTPError interface {
	error
	StatusCode() int
}

// BaseHTTPError despribes a basic HTTP error with a message.
type BaseHTTPError struct {
	Message string `json:"message"`
}
