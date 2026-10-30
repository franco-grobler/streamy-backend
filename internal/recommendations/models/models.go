// Package models holds the recommendations module's domain types and the
// interfaces its services implement.
package models

import (
	"errors"
	"time"
	"uuid"
)

// Errors the services report and the port and handlers map onto statuses.
var (
	// ErrNotFound is a missing row: a video outside the pool, a profile or a
	// snapshot that does not exist.
	ErrNotFound = errors.New("recommendations: not found")
	// ErrInvalid is a request the module cannot act on, such as a cursor it
	// did not issue.
	ErrInvalid = errors.New("recommendations: invalid request")
	// ErrJobActive is a rebuild requested while one is already pending.
	ErrJobActive = errors.New("recommendations: that job is already pending or running")
)

// Surface is where a ranked list will be shown.
type Surface int

// The surfaces, matching the contract's Surface enum.
const (
	SurfaceHome Surface = iota + 1
	SurfaceSubscriptions
	SurfaceTrending
	SurfaceRelated
)

// Source is which candidate generator produced a candidate. The values match
// the contract's CandidateSource enum.
type Source int

// The candidate sources, in contract order.
const (
	SourceSubscriptions Source = iota + 1
	SourceTrending
	SourceCovisitation
	SourceAffinity
	SourceFresh
)

// String is the source's name, as the API spells it.
func (s Source) String() string {
	switch s {
	case SourceSubscriptions:
		return "subscriptions"
	case SourceTrending:
		return "trending"
	case SourceCovisitation:
		return "covisitation"
	case SourceAffinity:
		return "affinity"
	case SourceFresh:
		return "fresh"
	default:
		return "unspecified"
	}
}

// Visibility is a video's visibility as the events report it.
type Visibility string

// The visibilities.
const (
	VisibilityPublic   Visibility = "public"
	VisibilityUnlisted Visibility = "unlisted"
	VisibilityPrivate  Visibility = "private"
)

// Affinity is one decayed interest in a category or a channel.
type Affinity struct {
	ID uuid.UUID
	// Weight is normalised to [0, 1] against the viewer's strongest interest
	// of the same kind.
	Weight     float64
	LastSeenAt time.Time
}

// Signals is a viewer's preference model, decayed to the time it was read.
type Signals struct {
	ViewerID   uuid.UUID
	Categories []Affinity
	Channels   []Affinity
	Region     string
	UpdatedAt  *time.Time
}

// Cold reports whether there is nothing to rank on.
func (s *Signals) Cold() bool {
	return s == nil || (len(s.Categories) == 0 && len(s.Channels) == 0)
}

// CategoryWeight is the viewer's normalised affinity for a category.
func (s *Signals) CategoryWeight(id *uuid.UUID) float64 {
	if s == nil || id == nil {
		return 0
	}

	return weightOf(s.Categories, *id)
}

// ChannelWeight is the viewer's normalised affinity for a channel.
func (s *Signals) ChannelWeight(id *uuid.UUID) float64 {
	if s == nil || id == nil {
		return 0
	}

	return weightOf(s.Channels, *id)
}

func weightOf(list []Affinity, id uuid.UUID) float64 {
	for _, a := range list {
		if a.ID == id {
			return a.Weight
		}
	}

	return 0
}

// Item is a video's ranking features.
type Item struct {
	VideoID         uuid.UUID
	ChannelID       *uuid.UUID
	CategoryID      *uuid.UUID
	DurationSeconds int32
	PublishedAt     time.Time
	Views           int64
	Likes           int64
	Dislikes        int64
	Velocity        float64
}

// Candidate is an item a source proposed, with what the sources know about
// it.
type Candidate struct {
	Item
	Sources []Source
	// Covisitation is the co-watch strength with the seed, normalised to
	// [0, 1] against the strongest, for the related surface.
	Covisitation float64
	// TrendingScore is the snapshot score, for the trending surface, which
	// is served in snapshot order rather than re-scored.
	TrendingScore float64
}

// HasSource reports whether s proposed the candidate.
func (c *Candidate) HasSource(s Source) bool {
	for _, x := range c.Sources {
		if x == s {
			return true
		}
	}

	return false
}

// Weights are a profile's scoring terms.
type Weights struct {
	Recency          float64
	Popularity       float64
	Affinity         float64
	Covisitation     float64
	DiversityPenalty float64
}

// Profile is a named weight set.
type Profile struct {
	Name              string
	Description       string
	Weights           Weights
	CandidatePoolSize int
	Active            bool
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Filter is what the final pass removes.
type Filter struct {
	SuppressedVideos   map[uuid.UUID]bool
	SuppressedChannels map[uuid.UUID]bool
	Watched            map[uuid.UUID]bool
}

// Removes reports whether the filter drops the item.
func (f Filter) Removes(it *Item) bool {
	if f.SuppressedVideos[it.VideoID] || f.Watched[it.VideoID] {
		return true
	}

	return it.ChannelID != nil && f.SuppressedChannels[*it.ChannelID]
}

// TrendingEntry is one ranked row of a snapshot.
type TrendingEntry struct {
	VideoID  uuid.UUID
	Rank     int
	Score    float64
	Velocity float64
}

// TrendingSnapshot is a precomputed ranking.
type TrendingSnapshot struct {
	Region     string
	CategoryID *uuid.UUID
	ComputedAt time.Time
	Items      []TrendingEntry
}

// JobKind is one of the offline rebuilds.
type JobKind string

// The rebuilds.
const (
	JobTrending     JobKind = "trending"
	JobCovisitation JobKind = "covisitation"
	JobDecay        JobKind = "decay"
)

// Job is one rebuild, queued or leased.
type Job struct {
	ID             uuid.UUID
	Kind           JobKind
	Region         string
	State          string
	WorkerID       string
	LeaseExpiresAt *time.Time
	RowsWritten    *int64
	FailureReason  string
	QueuedAt       time.Time
	StartedAt      *time.Time
	CompletedAt    *time.Time
}

// SuppressionKind is what a suppression names.
type SuppressionKind string

// The suppression targets.
const (
	SuppressVideo   SuppressionKind = "video"
	SuppressChannel SuppressionKind = "channel"
)
