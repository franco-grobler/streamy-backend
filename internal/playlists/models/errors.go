package models

import (
	"errors"
	"fmt"
)

// ErrNotFound is a missing resource, or one the caller may not see.
var ErrNotFound = errors.New("not found")

// ErrNoVideo is a video that does not exist, or that the caller may not
// watch, being saved to a playlist. It is also an ErrNotFound.
var ErrNoVideo = fmt.Errorf("video %w", ErrNotFound)

// ErrForbidden is a resource the caller may see but not change.
var ErrForbidden = errors.New("forbidden")

// ErrUnavailable is a consumed port that could not answer a question the
// request cannot proceed without.
var ErrUnavailable = errors.New("a dependency is unavailable")

// ConflictError is a request the resource's current state rules out.
type ConflictError struct{ Reason string }

func (e *ConflictError) Error() string { return e.Reason }

// Conflict returns a *ConflictError.
func Conflict(format string, args ...any) error {
	return &ConflictError{Reason: fmt.Sprintf(format, args...)}
}
