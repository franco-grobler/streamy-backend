// Package models holds the analytics module's domain types: the raw event
// row every subject is reduced to, and the shapes reports are built from.
// The schema is declared in schema.sql.
package models

import (
	"errors"
	"time"
	"uuid"
)

// Kind is what a raw event records.
type Kind string

// The raw event kinds, one per consumed subject or beacon kind.
const (
	KindSession        Kind = "session"
	KindHeartbeat      Kind = "heartbeat"
	KindView           Kind = "view"
	KindRating         Kind = "rating"
	KindSubscribe      Kind = "subscribe"
	KindUnsubscribe    Kind = "unsubscribe"
	KindComment        Kind = "comment"
	KindUncomment      Kind = "uncomment"
	KindNotification   Kind = "notification"
	KindProfile        Kind = "profile"
	KindChannel        Kind = "channel"
	KindImpression     Kind = "impression"
	KindThumbnailClick Kind = "thumbnail-click"
	KindCardClick      Kind = "card-click"
	KindShare          Kind = "share"
)

// Row is one raw event. Fields a kind does not use are left zero, and are
// stored as null.
type Row struct {
	EventID uuid.UUID
	// Seq is the position within a batched message; zero otherwise.
	Seq        int32
	Kind       Kind
	OccurredAt time.Time
	VideoID    *uuid.UUID
	ChannelID  *uuid.UUID
	UserID     *uuid.UUID
	SessionID  *uuid.UUID
	ClientID   string
	Label      string
	Device     string
	Position   *float64
	Playing    *bool
	Likes      *int16
	Dislikes   *int16
	Amount     *int32
}

// Granularity is which rollup a report reads.
type Granularity string

// The granularities.
const (
	Hour Granularity = "hour"
	Day  Granularity = "day"
)

// Period is a report's period, as it was interpreted.
type Period struct {
	// From and To are dates, inclusive, at midnight UTC.
	From, To    time.Time
	Granularity Granularity
	// Approximate is true when part of the period has events not yet
	// rolled up.
	Approximate bool
}

// Start is the first instant of the period.
func (p Period) Start() time.Time { return p.From }

// End is the instant after the period's last.
func (p Period) End() time.Time { return p.To.AddDate(0, 0, 1) }

// Days is the period's length in days.
func (p Period) Days() int { return int(p.End().Sub(p.Start()).Hours() / 24) }

// Totals are a report's figures. Not every report fills every field.
type Totals struct {
	Views             int64
	WatchSeconds      float64
	Likes             int64
	Dislikes          int64
	Comments          int64
	Impressions       int64
	Clicks            int64
	Shares            int64
	Sessions          int64
	SubscribersGained int64
	SubscribersLost   int64
}

// Add accumulates o into t.
func (t *Totals) Add(o Totals) {
	t.Views += o.Views
	t.WatchSeconds += o.WatchSeconds
	t.Likes += o.Likes
	t.Dislikes += o.Dislikes
	t.Comments += o.Comments
	t.Impressions += o.Impressions
	t.Clicks += o.Clicks
	t.Shares += o.Shares
	t.Sessions += o.Sessions
	t.SubscribersGained += o.SubscribersGained
	t.SubscribersLost += o.SubscribersLost
}

// AverageViewDuration is watch time over views, zero without views.
func (t Totals) AverageViewDuration() float64 {
	if t.Views == 0 {
		return 0
	}

	return t.WatchSeconds / float64(t.Views)
}

// EngagementRate is likes plus comments over views, zero without views.
func (t Totals) EngagementRate() float64 {
	if t.Views == 0 {
		return 0
	}

	return float64(t.Likes+t.Comments) / float64(t.Views)
}

// ClickThroughRate is views over impressions, zero without impressions.
func (t Totals) ClickThroughRate() float64 {
	if t.Impressions == 0 {
		return 0
	}

	return float64(t.Views) / float64(t.Impressions)
}

// Point is one step of a time series.
type Point struct {
	At time.Time
	Totals
}

// Sort orders a channel's videos.
type Sort string

// The sorts.
const (
	SortViews      Sort = "views"
	SortWatchTime  Sort = "watch-time"
	SortPublished  Sort = "published"
	SortEngagement Sort = "engagement"
)

// VideoCursor is where a page of a channel's videos resumes: after the
// video with this sort value and id.
type VideoCursor struct {
	Value float64
	ID    uuid.UUID
}

// VideoPerformance is one row of a channel's video table.
type VideoPerformance struct {
	VideoID     uuid.UUID
	PublishedAt *time.Time
	Duration    int32
	Totals      Totals
	// SortValue is what the page was ordered by, for the next cursor.
	SortValue float64
}

// Retention is a video's retention curve over a period.
type Retention struct {
	// Duration is the video's length; without one there is no curve.
	Duration int32
	// Sessions is the denominator: distinct sessions that played.
	Sessions int64
	// Buckets holds the sessions playing at each bucket, all of them.
	Buckets []int64
}

// Count is a labelled view count: a traffic source, or a demographic value.
type Count struct {
	Label string
	Views int64
}

// TrafficSource is where a view came from: the surface of the click on the
// platform that led to it, or external when none did. The values are the
// API's. The specification lists them as an open set, so no generated
// constant holds them: these are the only sources the rollup attributes a
// view to, and a new one is added here and to the specification together.
type TrafficSource string

// The traffic sources. Every beacon surface is one, and external is the rest.
const (
	SourceFeed        TrafficSource = "feed"
	SourceSearch      TrafficSource = "search"
	SourceRelated     TrafficSource = "related"
	SourcePlaylist    TrafficSource = "playlist"
	SourceChannelPage TrafficSource = "channel-page"
	SourceExternal    TrafficSource = "external"
)

// TrafficSources lists every source, in the specification's order.
var TrafficSources = []TrafficSource{
	SourceFeed, SourceSearch, SourceRelated, SourcePlaylist, SourceChannelPage,
	SourceExternal,
}

// Demographics are a video's views by dimension.
type Demographics struct {
	Geography []Count
	Device    []Count
}

// Realtime is a channel's near-real-time window.
type Realtime struct {
	WindowHours int32
	Totals      Totals
	Series      []Point
	TopVideos   []VideoPerformance
}

// Beacon is one client-side event.
type Beacon struct {
	Kind       Kind
	OccurredAt time.Time
	VideoID    *uuid.UUID
	ChannelID  *uuid.UUID
	Surface    string
	ClientID   string
}

// Errors the handlers translate into responses.
var (
	// ErrNotFound is a channel or video that does not exist.
	ErrNotFound = errors.New("analytics: not found")
	// ErrForbidden is a caller asking about a channel they do not own.
	ErrForbidden = errors.New("analytics: not the owner")
	// ErrUnavailable is a port the request depends on failing.
	ErrUnavailable = errors.New("analytics: a module this request depends on is unavailable")
	// ErrRateLimited is a client reporting beacons too fast, or the ingest
	// buffer too full to take them.
	ErrRateLimited = errors.New("analytics: too many beacons")
	// ErrStopped is a submission the ingest buffer could not take because
	// it has stopped.
	ErrStopped = errors.New("analytics: ingest stopped")
)

// InvalidError names the query parameter at fault.
type InvalidError struct {
	Field  string
	Reason string
}

func (e *InvalidError) Error() string { return "analytics: " + e.Field + ": " + e.Reason }
