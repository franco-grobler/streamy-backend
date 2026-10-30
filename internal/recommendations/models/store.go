package models

import (
	"context"
	"time"
	"uuid"
)

// RankingReader is what the online half reads. Every query is bounded by a
// limit, so a page's cost tracks the candidate pool and not the catalogue.
type RankingReader interface {
	// Signals returns the models of the given viewers, decayed to now. A
	// viewer without one is present and cold.
	Signals(ctx context.Context, viewers []uuid.UUID, now time.Time) (map[uuid.UUID]*Signals, error)
	// Item returns a video in the candidate pool, or ErrNotFound.
	Item(ctx context.Context, id uuid.UUID) (*Item, error)

	// SubscriptionCandidates are the newest pool videos from the channels
	// the viewer follows, published after since.
	SubscriptionCandidates(
		ctx context.Context, viewer uuid.UUID, since time.Time, limit int,
	) ([]Item, error)
	// TrendingCandidates are a snapshot's entries in rank order, and false
	// when no snapshot has been computed for the region and category.
	TrendingCandidates(
		ctx context.Context, region string, category *uuid.UUID, limit int,
	) ([]Candidate, bool, error)
	// AffinityCandidates are the newest pool videos in the given categories
	// or channels.
	AffinityCandidates(
		ctx context.Context, categories, channels []uuid.UUID, since time.Time, limit int,
	) ([]Item, error)
	// FreshCandidates are the newest pool videos, optionally in one
	// category.
	FreshCandidates(
		ctx context.Context, category *uuid.UUID, since time.Time, limit int,
	) ([]Item, error)
	// CovisitedCandidates are the pool videos most often watched alongside
	// seed, with their raw strength in Candidate.Covisitation.
	CovisitedCandidates(ctx context.Context, seed uuid.UUID, limit int) ([]Candidate, error)

	// Filter loads the viewer's suppressions and, when watchedSince is set,
	// which of ids the viewer has watched since then.
	Filter(
		ctx context.Context, viewer uuid.UUID, ids []uuid.UUID, watchedSince *time.Time,
	) (Filter, error)
}

// ProfileStore holds the ranking profiles.
type ProfileStore interface {
	// SyncProfiles writes the configured weights, and activates fallback
	// when no profile is active.
	SyncProfiles(ctx context.Context, profiles []Profile, fallback string) error
	Profiles(ctx context.Context) ([]Profile, error)
	// ActivateProfile makes name the only active profile, or reports
	// ErrNotFound.
	ActivateProfile(ctx context.Context, name string) (*Profile, error)
}

// JobStore holds the offline rebuilds and runs them.
type JobStore interface {
	// EnqueueJob queues a rebuild. When one is already pending it returns
	// that job and ErrJobActive.
	EnqueueJob(ctx context.Context, kind JobKind, region string) (*Job, error)
	// LeaseJob takes the oldest queued job, or one whose lease expired, with
	// FOR UPDATE SKIP LOCKED so replicas share the queue. It returns nil when
	// there is nothing to do.
	LeaseJob(ctx context.Context, worker string, lease time.Duration) (*Job, error)
	// FinishJob records the outcome of a leased job; a non-nil failure fails
	// it.
	FinishJob(ctx context.Context, job *Job, rows int64, failure error) error

	RebuildTrending(ctx context.Context, region string, now time.Time) (int64, error)
	RebuildCovisitation(ctx context.Context, now time.Time) (int64, error)
	Decay(ctx context.Context, now time.Time) (int64, error)
}
