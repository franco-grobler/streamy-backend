package api

import (
	"context"
	"encoding/base64"
	"errors"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"github.com/franco-grobler/go-api-gen/runtime/date"
	"github.com/franco-grobler/go-api-gen/runtime/optional"
	"github.com/franco-grobler/go-api-gen/runtime/validate"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// defaultLimit is the channel video page size when a request names none,
// as the specification's default says.
const defaultLimit = 25

var _ Handler = (*Service)(nil)

// Service implements the generated Handler over the module's service.
// Requests reach it decoded and validated against cmd/analytics/api.yaml.
// Every report is authorised against the owning channel: a creator sees
// their own figures and nobody else's.
type Service struct {
	reports models.Reports
}

// NewService returns the handler.
func NewService(reports models.Reports) *Service {
	return &Service{reports: reports}
}

// problem turns a domain error into the response the specification
// documents. Anything unrecognised is returned as it is, and becomes a 500
// with its detail withheld.
func problem(err error, resource string, id any) error {
	var invalid *models.InvalidError

	switch {
	case errors.Is(err, models.ErrNotFound):
		return apierr.NotFound(resource, id)
	case errors.Is(err, models.ErrForbidden):
		return apierr.Forbidden("the caller does not own this %s", resource)
	case errors.Is(err, models.ErrUnavailable):
		return apierr.New(http.StatusServiceUnavailable, "unavailable", "Service unavailable").
			WithDetail("a module this request depends on could not be reached")
	case errors.Is(err, models.ErrRateLimited):
		return apierr.New(http.StatusTooManyRequests, "rate_limited", "Too many requests").
			WithDetail("beacons are arriving faster than this client may send them")
	case errors.As(err, &invalid):
		return apierr.Validation().
			Field(validate.Query, invalid.Field).
			Fail("value_error", invalid.Reason)
	}

	return err
}

// observe times a report, by endpoint and period length.
func observe(ctx context.Context, endpoint string) func(days int) {
	start := time.Now()
	return func(days int) {
		analytics.QueryDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(
			attribute.String("endpoint", endpoint),
			attribute.Int("period.days", days),
		))
	}
}

// channelReport authorises the caller against a channel and interprets the
// period.
func (s *Service) channelReport(
	ctx context.Context,
	channel uuid.UUID,
	from, to date.Date,
	g string,
) (models.Period, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return models.Period{}, err
	}
	if err := s.reports.AuthorizeChannel(ctx, caller.UserID, channel); err != nil {
		return models.Period{}, problem(err, "channel", channel)
	}

	p, err := s.reports.Period(ctx, midnight(from), midnight(to), models.Granularity(g))
	if err != nil {
		return p, problem(err, "channel", channel)
	}

	return p, nil
}

// videoReport authorises the caller against a video and interprets the
// period.
func (s *Service) videoReport(
	ctx context.Context,
	video uuid.UUID,
	from, to date.Date,
	g string,
) (*videocontract.Video, models.Period, error) {
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, models.Period{}, err
	}
	v, err := s.reports.AuthorizeVideo(ctx, caller.UserID, video)
	if err != nil {
		return nil, models.Period{}, problem(err, "video", video)
	}

	p, err := s.reports.Period(ctx, midnight(from), midnight(to), models.Granularity(g))
	if err != nil {
		return nil, p, problem(err, "video", video)
	}

	return v, p, nil
}

// midnight is the start of a calendar day in UTC, where every report's
// periods are anchored. The API speaks in dates; the reports in instants.
func midnight(d date.Date) time.Time {
	if d.IsZero() {
		return time.Time{}
	}

	return d.In(time.UTC)
}

func toPeriod(p models.Period) GetChannelOverviewResponsePeriod {
	return GetChannelOverviewResponsePeriod{
		From:        date.Of(p.From.UTC()),
		To:          date.Of(p.To.UTC()),
		Granularity: GetChannelOverviewResponsePeriodGranularity(p.Granularity),
		Approximate: optional.Some(p.Approximate),
	}
}

// toTotals renders figures. duration, when known, gives the average
// percentage viewed; subscribers is whether the report is a channel's.
func toTotals(t models.Totals, duration int32, subscribers bool) GetChannelOverviewResponseTotals {
	out := GetChannelOverviewResponseTotals{
		Views:            optional.Some(t.Views),
		WatchTimeSeconds: optional.Some(int64(math.Round(t.WatchSeconds))),
		Likes:            optional.Some(t.Likes),
		Dislikes:         optional.Some(t.Dislikes),
		Comments:         optional.Some(t.Comments),
		Impressions:      optional.Some(t.Impressions),
	}
	if t.Views > 0 {
		out.AverageViewDurationSeconds = optional.Some(t.AverageViewDuration())
		out.EngagementRate = optional.Some(t.EngagementRate())
		if duration > 0 {
			out.AveragePercentageViewed = optional.Some(
				100 * t.AverageViewDuration() / float64(duration))
		}
	}
	if t.Impressions > 0 {
		out.ClickThroughRate = optional.Some(t.ClickThroughRate())
	}
	if subscribers {
		out.SubscribersGained = optional.Some(t.SubscribersGained)
		out.SubscribersLost = optional.Some(t.SubscribersLost)
	}

	return out
}

func toSeries(points []models.Point, subscribers bool) []GetChannelOverviewResponseSeriesItem {
	out := make([]GetChannelOverviewResponseSeriesItem, len(points))
	for i, p := range points {
		out[i] = GetChannelOverviewResponseSeriesItem{
			At:               p.At,
			Views:            optional.Some(p.Views),
			WatchTimeSeconds: optional.Some(int64(math.Round(p.WatchSeconds))),
			Likes:            optional.Some(p.Likes),
			Dislikes:         optional.Some(p.Dislikes),
			Comments:         optional.Some(p.Comments),
			Impressions:      optional.Some(p.Impressions),
		}
		if subscribers {
			out[i].SubscribersGained = optional.Some(p.SubscribersGained)
			out[i].SubscribersLost = optional.Some(p.SubscribersLost)
		}
	}

	return out
}

// clientKey names the client a beacon batch is rate-limited as: its own
// identifier, the signed-in caller, or its address.
func clientKey(r *http.Request, caller *uuid.UUID, events []RecordBeaconsBodyEventsItem) string {
	for _, e := range events {
		if id, ok := e.ClientID.Get(); ok && id != "" {
			return "client:" + id
		}
	}
	if caller != nil {
		return "user:" + caller.String()
	}
	if r == nil {
		return "unknown"
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}

	return "addr:" + host
}

// RecordBeacons implements Handler. Authentication is optional: a signed-in
// caller's beacons are attributed to them, so a later view of theirs can be
// traced to the surface they clicked.
func (s *Service) RecordBeacons(
	ctx context.Context,
	req RecordBeaconsRequest,
) (*RecordBeaconsResponse, error) {
	var caller *uuid.UUID
	if c, ok := authn.FromContext(ctx); ok {
		caller = &c.UserID
	}

	events := req.Body.Events
	beacons := make([]models.Beacon, len(events))
	for i, e := range events {
		beacons[i] = models.Beacon{
			Kind:       models.Kind(e.Kind),
			OccurredAt: e.OccurredAt,
			VideoID:    e.VideoID.Ptr(),
			ChannelID:  e.ChannelID.Ptr(),
			Surface:    string(e.Surface.Or("")),
			ClientID:   e.ClientID.Or(""),
		}
	}

	accepted, rejected, err := s.reports.RecordBeacons(ctx, caller,
		clientKey(req.Raw, caller, events), beacons)
	if err != nil {
		return nil, problem(err, "beacons", "")
	}

	return &RecordBeaconsResponse{
		Accepted: int32(min(accepted, math.MaxInt32)),
		Rejected: optional.Some(int32(min(rejected, math.MaxInt32))),
	}, nil
}

// GetChannelOverview implements Handler.
func (s *Service) GetChannelOverview(
	ctx context.Context,
	req GetChannelOverviewRequest,
) (*GetChannelOverviewResponse, error) {
	done := observe(ctx, "channel-overview")
	q := req.Query
	p, err := s.channelReport(ctx, req.Path.ID, q.From, q.To, string(q.Granularity.Or("day")))
	if err != nil {
		return nil, err
	}
	defer done(p.Days())

	points, totals, err := s.reports.ChannelOverview(ctx, req.Path.ID, p)
	if err != nil {
		return nil, err
	}

	return &GetChannelOverviewResponse{
		ChannelID: req.Path.ID,
		Period:    toPeriod(p),
		Totals:    toTotals(totals, 0, true),
		Series:    optional.Some(toSeries(points, true)),
	}, nil
}

// encodeCursor makes the opaque cursor for the page after v.
func encodeCursor(v models.VideoPerformance) string {
	raw := strconv.FormatFloat(v.SortValue, 'g', -1, 64) + "|" + v.VideoID.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(cursor string) (*models.VideoCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err == nil {
		if value, id, ok := strings.Cut(string(raw), "|"); ok {
			v, errV := strconv.ParseFloat(value, 64)
			parsed, errID := uuid.Parse(id)
			if errV == nil && errID == nil {
				return &models.VideoCursor{Value: v, ID: parsed}, nil
			}
		}
	}

	return nil, apierr.Validation().Field(validate.Query, "cursor").
		Fail("value_error", "the cursor is not one this API issued")
}

// performance renders one row of a video table, labelled when video
// answered.
func performance(
	v models.VideoPerformance,
	label *videocontract.Video,
) GetChannelVideosResponseItemsItem {
	out := GetChannelVideosResponseItemsItem{
		VideoID:     v.VideoID,
		PublishedAt: optional.FromPtr(v.PublishedAt),
	}
	duration := v.Duration
	if label != nil {
		out.Title = optional.Some(label.GetTitle())
		duration = max(duration, label.GetDurationSeconds())
		if out.PublishedAt.IsZero() && label.GetPublishedAt().IsValid() {
			out.PublishedAt = optional.Some(label.GetPublishedAt().AsTime())
		}
	}
	if duration > 0 {
		out.DurationSeconds = optional.Some(duration)
	}
	out.Totals = optional.Some(toTotals(v.Totals, duration, false))

	return out
}

// GetChannelVideos implements Handler.
func (s *Service) GetChannelVideos(
	ctx context.Context,
	req GetChannelVideosRequest,
) (*GetChannelVideosResponse, error) {
	done := observe(ctx, "channel-videos")
	q := req.Query
	p, err := s.channelReport(ctx, req.Path.ID, q.From, q.To, string(q.Granularity.Or("day")))
	if err != nil {
		return nil, err
	}
	defer done(p.Days())

	var after *models.VideoCursor
	if cursor, ok := q.Cursor.Get(); ok {
		if after, err = decodeCursor(cursor); err != nil {
			return nil, err
		}
	}

	rows, more, err := s.reports.ChannelVideos(ctx, req.Path.ID, p,
		models.Sort(q.Sort.Or("views")), after, int(q.Limit.Or(defaultLimit)))
	if err != nil {
		return nil, err
	}

	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.VideoID
	}
	labels := s.reports.Videos(ctx, ids)

	res := &GetChannelVideosResponse{
		Period: toPeriod(p),
		Items:  make([]GetChannelVideosResponseItemsItem, len(rows)),
	}
	for i, r := range rows {
		res.Items[i] = performance(r, labels[r.VideoID])
	}
	if more {
		res.NextCursor = optional.Some(encodeCursor(rows[len(rows)-1]))
	}

	return res, nil
}

// GetChannelSubscribers implements Handler.
func (s *Service) GetChannelSubscribers(
	ctx context.Context,
	req GetChannelSubscribersRequest,
) (*GetChannelSubscribersResponse, error) {
	done := observe(ctx, "channel-subscribers")
	q := req.Query
	p, err := s.channelReport(ctx, req.Path.ID, q.From, q.To, string(q.Granularity.Or("day")))
	if err != nil {
		return nil, err
	}
	defer done(p.Days())

	points, total, err := s.reports.ChannelSubscribers(ctx, req.Path.ID, p)
	if err != nil {
		return nil, err
	}

	var gained, lost int64
	series := make([]GetChannelOverviewResponseSeriesItem, len(points))
	for i, pt := range points {
		gained += pt.SubscribersGained
		lost += pt.SubscribersLost
		series[i] = GetChannelOverviewResponseSeriesItem{
			At:                pt.At,
			SubscribersGained: optional.Some(pt.SubscribersGained),
			SubscribersLost:   optional.Some(pt.SubscribersLost),
		}
	}

	return &GetChannelSubscribersResponse{
		ChannelID: req.Path.ID,
		Period:    toPeriod(p),
		Gained:    optional.Some(gained),
		Lost:      optional.Some(lost),
		Net:       optional.Some(gained - lost),
		Total:     optional.Some(total),
		Series:    optional.Some(series),
	}, nil
}

// GetChannelRealtime implements Handler, from the realtime window, and
// says it is approximate.
func (s *Service) GetChannelRealtime(
	ctx context.Context,
	req GetChannelRealtimeRequest,
) (*GetChannelRealtimeResponse, error) {
	done := observe(ctx, "channel-realtime")
	caller, err := authn.Require(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.reports.AuthorizeChannel(ctx, caller.UserID, req.Path.ID); err != nil {
		return nil, problem(err, "channel", req.Path.ID)
	}

	rt, err := s.reports.ChannelRealtime(ctx, req.Path.ID)
	if err != nil {
		return nil, err
	}
	defer done(int(math.Ceil(float64(rt.WindowHours) / 24)))

	ids := make([]uuid.UUID, len(rt.TopVideos))
	for i, v := range rt.TopVideos {
		ids[i] = v.VideoID
	}
	labels := s.reports.Videos(ctx, ids)
	top := make([]GetChannelVideosResponseItemsItem, len(rt.TopVideos))
	for i, v := range rt.TopVideos {
		top[i] = performance(v, labels[v.VideoID])
	}

	series := make([]GetChannelOverviewResponseSeriesItem, len(rt.Series))
	for i, pt := range rt.Series {
		series[i] = GetChannelOverviewResponseSeriesItem{
			At:               pt.At,
			Views:            optional.Some(pt.Views),
			WatchTimeSeconds: optional.Some(int64(math.Round(pt.WatchSeconds))),
		}
	}

	return &GetChannelRealtimeResponse{
		ChannelID:        req.Path.ID,
		Approximate:      true,
		WindowHours:      optional.Some(rt.WindowHours),
		Views:            optional.Some(rt.Totals.Views),
		WatchTimeSeconds: optional.Some(int64(math.Round(rt.Totals.WatchSeconds))),
		Series:           optional.Some(series),
		TopVideos:        optional.Some(top),
	}, nil
}

// GetVideoOverview implements Handler.
func (s *Service) GetVideoOverview(
	ctx context.Context,
	req GetVideoOverviewRequest,
) (*GetVideoOverviewResponse, error) {
	done := observe(ctx, "video-overview")
	q := req.Query
	v, p, err := s.videoReport(ctx, req.Path.ID, q.From, q.To, string(q.Granularity.Or("day")))
	if err != nil {
		return nil, err
	}
	defer done(p.Days())

	points, totals, err := s.reports.VideoOverview(ctx, req.Path.ID, p)
	if err != nil {
		return nil, err
	}

	res := &GetVideoOverviewResponse{
		VideoID: req.Path.ID,
		Title:   optional.Some(v.GetTitle()),
		Period:  toPeriod(p),
		Totals:  toTotals(totals, v.GetDurationSeconds(), false),
		Series:  optional.Some(toSeries(points, false)),
	}
	if v.GetDurationSeconds() > 0 {
		res.DurationSeconds = optional.Some(v.GetDurationSeconds())
	}
	if v.GetPublishedAt().IsValid() {
		res.PublishedAt = optional.Some(v.GetPublishedAt().AsTime())
	}

	return res, nil
}

// GetVideoRetention implements Handler. Every bucket is listed, each with
// the share of playing sessions still playing at its position.
func (s *Service) GetVideoRetention(
	ctx context.Context,
	req GetVideoRetentionRequest,
) (*GetVideoRetentionResponse, error) {
	done := observe(ctx, "video-retention")
	q := req.Query
	v, p, err := s.videoReport(ctx, req.Path.ID, q.From, q.To, string(q.Granularity.Or("day")))
	if err != nil {
		return nil, err
	}
	defer done(p.Days())

	r, err := s.reports.Retention(ctx, req.Path.ID, p, v.GetDurationSeconds())
	if err != nil {
		return nil, err
	}

	res := &GetVideoRetentionResponse{
		VideoID: req.Path.ID,
		Period:  toPeriod(p),
		Buckets: make([]GetVideoRetentionResponseBucketsItem, len(r.Buckets)),
	}
	if r.Duration > 0 {
		res.DurationSeconds = optional.Some(r.Duration)
	}
	for i, n := range r.Buckets {
		share := 0.0
		if r.Sessions > 0 {
			share = min(float64(n)/float64(r.Sessions), 1)
		}
		res.Buckets[i] = GetVideoRetentionResponseBucketsItem{
			Bucket:          int32(i),
			PositionSeconds: float64(i) * float64(r.Duration) / float64(len(r.Buckets)),
			Share:           share,
		}
	}

	return res, nil
}

// GetVideoTrafficSources implements Handler.
func (s *Service) GetVideoTrafficSources(
	ctx context.Context,
	req GetVideoTrafficSourcesRequest,
) (*GetVideoTrafficSourcesResponse, error) {
	done := observe(ctx, "video-traffic-sources")
	q := req.Query
	_, p, err := s.videoReport(ctx, req.Path.ID, q.From, q.To, string(q.Granularity.Or("day")))
	if err != nil {
		return nil, err
	}
	defer done(p.Days())

	counts, err := s.reports.TrafficSources(ctx, req.Path.ID, p)
	if err != nil {
		return nil, err
	}

	res := &GetVideoTrafficSourcesResponse{
		VideoID: req.Path.ID,
		Period:  toPeriod(p),
		Items:   make([]GetVideoTrafficSourcesResponseItemsItem, len(counts)),
	}
	for i, c := range counts {
		res.Items[i] = GetVideoTrafficSourcesResponseItemsItem{
			Source: GetVideoTrafficSourcesResponseItemsItemSource(c.Label),
			Views:  c.Views,
		}
	}

	return res, nil
}

// shares renders counts with each one's share of their sum.
func shares(counts []models.Count) []GetVideoDemographicsResponseGeographyItem {
	var total int64
	for _, c := range counts {
		total += c.Views
	}

	out := make([]GetVideoDemographicsResponseGeographyItem, len(counts))
	for i, c := range counts {
		out[i] = GetVideoDemographicsResponseGeographyItem{Value: c.Label, Views: c.Views}
		if total > 0 {
			out[i].Share = optional.Some(float64(c.Views) / float64(total))
		}
	}

	return out
}

// GetVideoDemographics implements Handler: geography and device, from the
// sessions behind the views. No event carries a viewer's language, so that
// dimension is left out.
func (s *Service) GetVideoDemographics(
	ctx context.Context,
	req GetVideoDemographicsRequest,
) (*GetVideoDemographicsResponse, error) {
	done := observe(ctx, "video-demographics")
	q := req.Query
	_, p, err := s.videoReport(ctx, req.Path.ID, q.From, q.To, string(q.Granularity.Or("day")))
	if err != nil {
		return nil, err
	}
	defer done(p.Days())

	d, err := s.reports.Demographics(ctx, req.Path.ID, p)
	if err != nil {
		return nil, err
	}

	return &GetVideoDemographicsResponse{
		VideoID:   req.Path.ID,
		Period:    toPeriod(p),
		Geography: optional.Some(shares(d.Geography)),
		Device:    optional.Some(shares(d.Device)),
	}, nil
}

// GetVideoEngagement implements Handler.
func (s *Service) GetVideoEngagement(
	ctx context.Context,
	req GetVideoEngagementRequest,
) (*GetVideoEngagementResponse, error) {
	done := observe(ctx, "video-engagement")
	q := req.Query
	v, p, err := s.videoReport(ctx, req.Path.ID, q.From, q.To, string(q.Granularity.Or("day")))
	if err != nil {
		return nil, err
	}
	defer done(p.Days())

	points, totals, err := s.reports.VideoOverview(ctx, req.Path.ID, p)
	if err != nil {
		return nil, err
	}

	return &GetVideoEngagementResponse{
		VideoID: req.Path.ID,
		Period:  toPeriod(p),
		Totals:  optional.Some(toTotals(totals, v.GetDurationSeconds(), false)),
		Series:  optional.Some(toSeries(points, false)),
	}, nil
}
