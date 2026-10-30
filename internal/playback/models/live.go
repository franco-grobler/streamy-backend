package models

import (
	"context"
	"errors"
	"time"
	"uuid"
)

// ErrNotLive is a session the live store does not hold: it was never there,
// its state expired, or the store restarted. The caller seeds it from the
// database and tries again.
var ErrNotLive = errors.New("playback: session not live")

// LiveSession is a session's live state: the stored record and what
// crediting the next heartbeat needs, plus what the next flush owes the
// database.
type LiveSession struct {
	Record SessionRecord
	// Playing is whether the previous sample was playing.
	Playing bool
	// Quality is the last reported rendition.
	Quality string
	// Last is when the previous sample arrived; watch time is credited
	// against it.
	Last time.Time
	// Dirty is a record not yet written since it changed.
	Dirty bool
	// ViewPending is a view crossed at ViewAt and not yet written.
	ViewPending bool
	ViewAt      time.Time
	// ResumeDirty is a resume position, last moved at PositionTime, not yet
	// written; ResumeAt is when one was last written.
	ResumeDirty  bool
	ResumeAt     time.Time
	PositionTime time.Time
}

// Beat is one heartbeat as the live store applies it. Now comes from the
// caller, so every replica, and a test's clock, decides time the same way.
type Beat struct {
	Now       time.Time
	Position  float64
	Rate      float64
	Quality   string
	Buffering bool
	Paused    bool
}

// BeatResult is what applying a beat changed.
type BeatResult struct {
	// VideoID and ViewerID describe the session, for the heartbeat event and
	// the metrics.
	VideoID  uuid.UUID
	ViewerID *uuid.UUID
	// ViewCrossed is this beat taking the session over the view threshold.
	// It is true for exactly one beat of a session, whichever replica
	// applied it.
	ViewCrossed bool
	// Switched is a change of rendition.
	Switched bool
}

// Claim is a session taken from the live store for one flush: its state,
// and which writes this flush owes it. Claims are exclusive, so no two
// flushes write the same change.
type Claim struct {
	State   LiveSession
	Session bool
	View    bool
	Resume  bool
}

// LiveSessions holds the live state of every open session, shared by every
// replica. Each method is atomic with respect to every other, on every
// replica.
//
// A heartbeat, an end or a sweep for a session the store does not hold
// returns ErrNotLive; one for a session that was forgotten returns
// ErrNotFound; one for a session that has ended returns ErrEnded.
type LiveSessions interface {
	// Open adds a new session, owed a write.
	Open(ctx context.Context, s LiveSession) error
	// Seed adds a session loaded from the database, unless the store holds
	// it already, and reports whether it did. Two replicas seeding at once
	// therefore agree on one state.
	Seed(ctx context.Context, s LiveSession) (bool, error)
	// Heartbeat applies one beat by playback.md's crediting rules.
	Heartbeat(ctx context.Context, id uuid.UUID, b Beat) (BeatResult, error)
	// End ends a session and claims it, so the caller writes its final state.
	End(ctx context.Context, id uuid.UUID, now time.Time) (Claim, error)
	// Claim takes up to limit sessions that are owed writes as of now.
	Claim(ctx context.Context, now time.Time, limit int) ([]Claim, error)
	// Restore returns claims whose write failed, for a later flush.
	Restore(ctx context.Context, claims []Claim, now time.Time) error
	// Sweep ends up to limit sessions silent since before cutoff and returns
	// them.
	Sweep(ctx context.Context, now, cutoff time.Time, limit int) ([]SessionRecord, error)
	// EndVideo ends the open sessions of a video and returns them.
	EndVideo(ctx context.Context, videoID uuid.UUID, now time.Time) ([]SessionRecord, error)
	// ForgetVideo and ForgetViewer drop the sessions of a video or a viewer,
	// whose rows are being deleted, so nothing writes them back, and report
	// how many of them were still open.
	ForgetVideo(ctx context.Context, videoID uuid.UUID) (int, error)
	ForgetViewer(ctx context.Context, viewerID uuid.UUID) (int, error)
}
