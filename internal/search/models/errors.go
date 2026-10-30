package models

import "errors"

// ErrNotFound is a document that is not in the index.
var ErrNotFound = errors.New("not found")

// ErrReindexRunning is a rebuild requested while another is queued or
// running.
var ErrReindexRunning = errors.New("a rebuild is already queued or running")
