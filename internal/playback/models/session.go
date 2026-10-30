package models

import (
	"context"
	"errors"
	"time"
	"uuid"

	contract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
)

// ErrNotFound is a session, or a resume position, that does not exist.
var ErrNotFound = errors.New("playback: not found")

// ErrEnded is a session that has already ended.
var ErrEnded = errors.New("playback: session ended")

// SessionRecord is a session as it is stored.
type SessionRecord struct {
	ID              uuid.UUID
	VideoID         uuid.UUID
	ChannelID       *uuid.UUID
	ViewerID        *uuid.UUID
	ClientID        string
	Device          string
	StartedAt       time.Time
	LastHeartbeatAt *time.Time
	EndedAt         *time.Time
	Position        float64
	Watched         float64
	Buffering       float64
	Threshold       float64
	ViewRecorded    bool
}

// ViewerKey identifies who watched, for collapsing repeated views.
func (s SessionRecord) ViewerKey() string {
	if s.ViewerID != nil {
		return s.ViewerID.String()
	}

	return "client:" + s.ClientID
}

// ResumePosition is where a viewer stopped in a video.
type ResumePosition struct {
	ViewerID  uuid.UUID
	VideoID   uuid.UUID
	Position  float64
	UpdatedAt time.Time
}

// View is a session that crossed the view threshold.
type View struct {
	Session SessionRecord
	At      time.Time
}

// Batch is one flush: everything buffered since the last.
type Batch struct {
	Sessions   []SessionRecord
	Positions  []ResumePosition
	Started    []*contract.PlaybackSessionStarted
	Heartbeats []*contract.Heartbeat
	Views      []View
}

// Empty reports whether the batch has nothing to write.
func (b Batch) Empty() bool {
	return len(b.Sessions) == 0 && len(b.Positions) == 0 && len(b.Started) == 0 &&
		len(b.Heartbeats) == 0 && len(b.Views) == 0
}

// Store is the playback schema.
type Store interface {
	// Write applies a batch in one transaction, publishing its events
	// through the outbox, heartbeats maxBatch per message. It reports the
	// size of each heartbeat message.
	Write(ctx context.Context, b Batch, maxBatch int, dedupe time.Duration) ([]int, error)
	// Session loads a stored session, for a heartbeat that reached a replica
	// other than the one that opened it.
	Session(ctx context.Context, id uuid.UUID) (*SessionRecord, error)
	// Position reads a resume position.
	Position(ctx context.Context, viewerID, videoID uuid.UUID) (*ResumePosition, error)
	// SetPosition writes a resume position unless a newer one is stored, and
	// returns what is stored.
	SetPosition(ctx context.Context, p ResumePosition) (*ResumePosition, error)
	// CloseSilent ends stored sessions silent since before cutoff, which
	// covers those whose replica died.
	CloseSilent(ctx context.Context, cutoff time.Time) (int64, error)
}
