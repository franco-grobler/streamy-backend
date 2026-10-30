// Package models holds the feed module's domain types: a page and its cards,
// and the providers a page is hydrated from.
package models

import (
	"time"
	"uuid"
)

// Surface is which feed a page belongs to.
type Surface string

// The surfaces.
const (
	SurfaceHome          Surface = "home"
	SurfaceSubscriptions Surface = "subscriptions"
	SurfaceTrending      Surface = "trending"
	SurfaceRelated       Surface = "related"
)

// Provider is a module a page calls.
type Provider string

// The providers, named as the API's degraded list names them.
const (
	ProviderRecommendations Provider = "recommendations"
	ProviderVideo           Provider = "video"
	ProviderUsers           Provider = "users"
	ProviderEngagement      Provider = "engagement"
	ProviderComments        Provider = "comments"
)

// Source is the recommendations contract's CandidateSource, by name. The API
// maps it onto its own enum.
type Source string

// The candidate sources.
const (
	SourceSubscriptions Source = "subscriptions"
	SourceTrending      Source = "trending"
	SourceCovisitation  Source = "covisitation"
	SourceAffinity      Source = "affinity"
	SourceFresh         Source = "fresh"
)

// Card is one hydrated item. A field whose provider was unavailable is
// absent rather than zero, so a missing count is distinguishable from a
// count of nothing.
type Card struct {
	VideoID          uuid.UUID  `json:"videoId"`
	Title            string     `json:"title"`
	Description      string     `json:"description,omitempty"`
	ChannelID        *uuid.UUID `json:"channelId,omitempty"`
	ChannelTitle     string     `json:"channelTitle,omitempty"`
	ChannelAvatarURL string     `json:"channelAvatarUrl,omitempty"`
	ThumbnailURL     string     `json:"thumbnailUrl,omitempty"`
	DurationSeconds  *int32     `json:"durationSeconds,omitempty"`
	PublishedAt      *time.Time `json:"publishedAt,omitempty"`
	Views            *int64     `json:"views,omitempty"`
	Likes            *int64     `json:"likes,omitempty"`
	CommentCount     *int64     `json:"commentCount,omitempty"`
	// ViewerRating is "like" or "dislike", empty when there is none.
	ViewerRating     string `json:"viewerRating,omitempty"`
	ViewerSubscribed *bool  `json:"viewerSubscribed,omitempty"`
	Source           Source `json:"source,omitempty"`
}

// Page is a hydrated page.
type Page struct {
	Cards      []Card     `json:"cards"`
	NextCursor string     `json:"nextCursor,omitempty"`
	Degraded   []Provider `json:"degraded,omitempty"`
}

// Degrade records that a provider's data is missing from the page.
func (p *Page) Degrade(provider Provider) {
	for _, d := range p.Degraded {
		if d == provider {
			return
		}
	}
	p.Degraded = append(p.Degraded, provider)
}

// VideoIDs are the videos on the page.
func (p *Page) VideoIDs() []uuid.UUID {
	out := make([]uuid.UUID, len(p.Cards))
	for i, c := range p.Cards {
		out[i] = c.VideoID
	}

	return out
}

// ChannelIDs are the channels on the page, once each.
func (p *Page) ChannelIDs() []uuid.UUID {
	seen := map[uuid.UUID]bool{}
	out := []uuid.UUID{}
	for _, c := range p.Cards {
		if c.ChannelID != nil && !seen[*c.ChannelID] {
			seen[*c.ChannelID] = true
			out = append(out, *c.ChannelID)
		}
	}

	return out
}
