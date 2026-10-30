package models

import "fmt"

// Status is where a video is in its lifecycle.
type Status string

// The lifecycle states.
const (
	StatusDraft      Status = "draft"
	StatusUploading  Status = "uploading"
	StatusUploaded   Status = "uploaded"
	StatusProcessing Status = "processing"
	StatusReady      Status = "ready"
	StatusPublished  Status = "published"
	StatusFailed     Status = "failed"
	StatusDeleted    Status = "deleted"
)

// Statuses lists every state, in lifecycle order.
var Statuses = []Status{
	StatusDraft, StatusUploading, StatusUploaded, StatusProcessing,
	StatusReady, StatusPublished, StatusFailed, StatusDeleted,
}

// transitions is the lifecycle of docs/design/video.md:
//
//	draft → uploading → uploaded → processing → ready → published
//	                        ↓           ↓
//	                     failed      failed
//	                                              published → deleted
//
// with two additions the design's diagram leaves implicit. An abandoned or
// expired upload session returns its video from uploading to draft, so a
// new session can be opened against it. And a creator may delete a video
// in any state, not only once published, since a draft or a failed encode
// must be removable too.
var transitions = map[Status][]Status{
	StatusDraft:      {StatusUploading, StatusDeleted},
	StatusUploading:  {StatusUploaded, StatusDraft, StatusDeleted},
	StatusUploaded:   {StatusProcessing, StatusFailed, StatusDeleted},
	StatusProcessing: {StatusReady, StatusFailed, StatusDeleted},
	StatusReady:      {StatusPublished, StatusDeleted},
	StatusPublished:  {StatusDeleted},
	StatusFailed:     {StatusDeleted},
	StatusDeleted:    nil,
}

// Valid reports whether s is a known state.
func (s Status) Valid() bool {
	_, ok := transitions[s]
	return ok
}

// CanTransition reports whether a video may move from one state to another.
func CanTransition(from, to Status) bool {
	for _, next := range transitions[from] {
		if next == to {
			return true
		}
	}

	return false
}

// IllegalTransitionError is a move the lifecycle does not allow.
type IllegalTransitionError struct {
	From, To Status
}

func (e *IllegalTransitionError) Error() string {
	return fmt.Sprintf("a %s video cannot become %s", e.From, e.To)
}

// Transition returns nil if from → to is legal, and an
// *IllegalTransitionError otherwise.
func Transition(from, to Status) error {
	if !CanTransition(from, to) {
		return &IllegalTransitionError{From: from, To: to}
	}

	return nil
}
