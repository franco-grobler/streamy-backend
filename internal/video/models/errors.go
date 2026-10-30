package models

import (
	"errors"
	"fmt"
)

// ErrNotFound is a missing resource, or one the caller may not see.
var ErrNotFound = errors.New("not found")

// ErrForbidden is a resource the caller may see but not change.
var ErrForbidden = errors.New("forbidden")

// ErrNoChannel is a caller without a channel to publish under.
var ErrNoChannel = errors.New("the caller has no channel to publish under")

// ErrUnavailable is a consumed port that could not answer.
var ErrUnavailable = errors.New("a dependency is unavailable")

// ConflictError is a request the resource's current state rules out.
type ConflictError struct{ Reason string }

func (e *ConflictError) Error() string { return e.Reason }

// Conflict returns a *ConflictError.
func Conflict(format string, args ...any) error {
	return &ConflictError{Reason: fmt.Sprintf(format, args...)}
}

// InvalidError is input that passed the schema but fails a rule only the
// module can check, such as a category that does not exist.
type InvalidError struct {
	// Field is the JSON property at fault.
	Field  string
	Reason string
}

func (e *InvalidError) Error() string { return e.Field + ": " + e.Reason }

// Invalid returns an *InvalidError.
func Invalid(field, format string, args ...any) error {
	return &InvalidError{Field: field, Reason: fmt.Sprintf(format, args...)}
}
