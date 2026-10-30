package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"
	"uuid"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Period interprets a report's period. Dates are inclusive. Hourly
// granularity is honoured only while hourly rollups cover the whole
// period; further back it is served daily, as the specification says.
func (s *Service) Period(
	ctx context.Context,
	from, to time.Time,
	g models.Granularity,
) (models.Period, error) {
	day := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
	p := models.Period{From: day(from), To: day(to), Granularity: g}
	if p.Granularity == "" {
		p.Granularity = models.Day
	}

	if p.To.Before(p.From) {
		return p, &models.InvalidError{Field: "to", Reason: "the period ends before it starts"}
	}
	if p.Days() > s.config.Reporting.MaxDays {
		return p, &models.InvalidError{
			Field:  "from",
			Reason: fmt.Sprintf("a period covers at most %d days", s.config.Reporting.MaxDays),
		}
	}
	if p.Granularity == models.Hour &&
		p.Start().Before(s.clock().Add(-s.config.Rollup.HourlyRetention)) {
		p.Granularity = models.Day
	}

	// Approximate while any window in the period holds events not yet
	// rolled up.
	err := s.db.QueryRowContext(ctx, `select exists (
			select 1 from analytics.rollup_windows
			where version > rolled_version and window_start >= $1 and window_start < $2
		)`, p.Start(), p.End()).Scan(&p.Approximate)

	return p, wrap("read rollup state", err)
}

// rollupTables are the video and channel rollups at a granularity, with
// their time column.
func rollupTables(g models.Granularity) (video, channel, column string) {
	if g == models.Hour {
		return "analytics.video_hourly", "analytics.channel_hourly", "hour"
	}

	return "analytics.video_daily", "analytics.channel_daily", "day"
}

// at converts a rollup's time column to the instant a point starts.
func at(column string) string {
	if column == "day" {
		return "(day::timestamp at time zone 'UTC')"
	}

	return column
}

// videoTotals sums video rollups, in the order totalsDest scans them.
const videoTotals = `coalesce(sum(views), 0) as views,
	coalesce(sum(watch_seconds), 0) as watch_seconds, coalesce(sum(likes), 0) as likes,
	coalesce(sum(dislikes), 0) as dislikes, coalesce(sum(comments), 0) as comments,
	coalesce(sum(impressions), 0) as impressions, coalesce(sum(clicks), 0) as clicks,
	coalesce(sum(shares), 0) as shares`

// series reads a time series of video rollups matching a filter, and sums
// it.
func (s *Service) series(
	ctx context.Context,
	p models.Period,
	filter string,
	arg any,
) ([]models.Point, models.Totals, error) {
	table, _, column := rollupTables(p.Granularity)

	rows, err := s.db.QueryContext(ctx, `select `+at(column)+`, `+videoTotals+`
		from `+table+` where `+filter+` = $1 and `+at(column)+` >= $2 and `+at(column)+` < $3
		group by 1 order by 1`, arg, p.Start(), p.End())
	if err != nil {
		return nil, models.Totals{}, wrap("read series", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		points []models.Point
		totals models.Totals
	)
	for rows.Next() {
		var pt models.Point
		if err := rows.Scan(append([]any{&pt.At}, totalsDest(&pt.Totals)...)...); err != nil {
			return nil, models.Totals{}, wrap("read series", err)
		}
		pt.At = pt.At.UTC()
		points = append(points, pt)
		totals.Add(pt.Totals)
	}

	return points, totals, wrap("read series", rows.Err())
}

func totalsDest(t *models.Totals) []any {
	return []any{
		&t.Views, &t.WatchSeconds, &t.Likes, &t.Dislikes, &t.Comments,
		&t.Impressions, &t.Clicks, &t.Shares,
	}
}

// subscriberSeries reads a channel's gains and losses.
func (s *Service) subscriberSeries(
	ctx context.Context,
	channel uuid.UUID,
	p models.Period,
) ([]models.Point, error) {
	_, table, column := rollupTables(p.Granularity)

	rows, err := s.db.QueryContext(ctx, `select `+at(column)+`,
			sum(subscribers_gained), sum(subscribers_lost)
		from `+table+` where channel_id = $1 and `+at(column)+` >= $2 and `+at(column)+` < $3
		group by 1 order by 1`, channel.String(), p.Start(), p.End())
	if err != nil {
		return nil, wrap("read subscribers", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.Point
	for rows.Next() {
		var pt models.Point
		if err := rows.Scan(&pt.At, &pt.SubscribersGained, &pt.SubscribersLost); err != nil {
			return nil, wrap("read subscribers", err)
		}
		pt.At = pt.At.UTC()
		out = append(out, pt)
	}

	return out, wrap("read subscribers", rows.Err())
}

// merge folds b's points into a's, by time.
func merge(a, b []models.Point) []models.Point {
	byTime := map[time.Time]*models.Point{}
	out := append([]models.Point(nil), a...)
	for i := range out {
		byTime[out[i].At] = &out[i]
	}
	for _, pt := range b {
		if existing, ok := byTime[pt.At]; ok {
			existing.Add(pt.Totals)
			continue
		}
		out = append(out, pt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })

	return out
}

// ChannelOverview is a channel's figures over a period: its videos'
// rollups and its subscriber changes.
func (s *Service) ChannelOverview(
	ctx context.Context,
	channel uuid.UUID,
	p models.Period,
) ([]models.Point, models.Totals, error) {
	points, totals, err := s.series(ctx, p, "channel_id", channel.String())
	if err != nil {
		return nil, totals, err
	}

	subs, err := s.subscriberSeries(ctx, channel, p)
	if err != nil {
		return nil, totals, err
	}
	for _, pt := range subs {
		totals.SubscribersGained += pt.SubscribersGained
		totals.SubscribersLost += pt.SubscribersLost
	}

	return merge(points, subs), totals, nil
}

// VideoOverview is one video's figures over a period.
func (s *Service) VideoOverview(
	ctx context.Context,
	video uuid.UUID,
	p models.Period,
) ([]models.Point, models.Totals, error) {
	return s.series(ctx, p, "video_id", video.String())
}

// ChannelSubscribers is a channel's gains and losses over a period, and
// its net total since records began.
func (s *Service) ChannelSubscribers(
	ctx context.Context,
	channel uuid.UUID,
	p models.Period,
) ([]models.Point, int64, error) {
	points, err := s.subscriberSeries(ctx, channel, p)
	if err != nil {
		return nil, 0, err
	}

	var total int64
	err = s.db.QueryRowContext(ctx, `select coalesce(sum(subscribers_gained - subscribers_lost), 0)
		from analytics.channel_daily where channel_id = $1`, channel.String()).Scan(&total)

	return points, total, wrap("read subscriber total", err)
}

// sortKeys are the expressions a channel's videos may be ordered by.
var sortKeys = map[models.Sort]string{
	models.SortViews:      `coalesce(a.views, 0)::float8`,
	models.SortWatchTime:  `coalesce(a.watch_seconds, 0)::float8`,
	models.SortEngagement: `(coalesce(a.likes, 0) + coalesce(a.comments, 0))::float8`,
	models.SortPublished:  `coalesce(extract(epoch from v.published_at), 0)::float8`,
}

// ChannelVideos is a page of a channel's videos with their figures over a
// period, best first by the sort, with keyset pagination over the sort
// value and the video id. A published video with no figures is listed with
// zeros; a deleted one is not listed.
func (s *Service) ChannelVideos(
	ctx context.Context,
	channel uuid.UUID,
	p models.Period,
	by models.Sort,
	after *models.VideoCursor,
	limit int,
) ([]models.VideoPerformance, bool, error) {
	key, ok := sortKeys[by]
	if !ok {
		key = sortKeys[models.SortViews]
	}
	table, _, column := rollupTables(p.Granularity)

	var afterValue, afterID any
	if after != nil {
		afterValue, afterID = after.Value, after.ID.String()
	}

	rows, err := s.db.QueryContext(ctx, `with a as (
			select video_id, `+videoTotals+`
			from `+table+` where channel_id = $1 and `+at(column)+` >= $2 and `+at(column)+` < $3
			group by video_id
		), ranked as (
			select coalesce(a.video_id, v.video_id) as video_id, v.published_at,
				coalesce(v.duration_seconds, 0) as duration,
				coalesce(a.views, 0), coalesce(a.watch_seconds, 0), coalesce(a.likes, 0),
				coalesce(a.dislikes, 0), coalesce(a.comments, 0), coalesce(a.impressions, 0),
				coalesce(a.clicks, 0), coalesce(a.shares, 0), `+key+` as sort_value
			from a full join (
				select video_id, published_at, duration_seconds from analytics.videos
				where channel_id = $1 and deleted_at is null
			) v on v.video_id = a.video_id
			where not exists (select 1 from analytics.videos d
				where d.video_id = coalesce(a.video_id, v.video_id) and d.deleted_at is not null)
		)
		select * from ranked
		where $4::float8 is null or (sort_value, video_id) < ($4::float8, $5::uuid)
		order by sort_value desc, video_id desc limit $6`,
		channel.String(), p.Start(), p.End(), afterValue, afterID, limit+1)
	if err != nil {
		return nil, false, wrap("read channel videos", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.VideoPerformance
	for rows.Next() {
		var v models.VideoPerformance
		dest := append([]any{pg.UUID(&v.VideoID), &v.PublishedAt, &v.Duration},
			totalsDest(&v.Totals)...)
		if err := rows.Scan(append(dest, &v.SortValue)...); err != nil {
			return nil, false, wrap("read channel videos", err)
		}
		if v.PublishedAt != nil {
			t := v.PublishedAt.UTC()
			v.PublishedAt = &t
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, false, wrap("read channel videos", err)
	}

	more := len(out) > limit
	if more {
		out = out[:limit]
	}

	return out, more, nil
}

// Retention is a video's retention curve over a period. duration is the
// video's length when the caller knows it; the catalogue's is used
// otherwise.
func (s *Service) Retention(
	ctx context.Context,
	video uuid.UUID,
	p models.Period,
	duration int32,
) (models.Retention, error) {
	r := models.Retention{Duration: duration}
	if r.Duration <= 0 {
		err := s.db.QueryRowContext(ctx, `select duration_seconds from analytics.videos
			where video_id = $1`, video.String()).Scan(&r.Duration)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return r, wrap("read duration", err)
		}
	}
	if r.Duration <= 0 {
		return r, nil
	}

	if err := s.db.QueryRowContext(ctx, `select coalesce(sum(sessions), 0)
		from analytics.video_daily where video_id = $1 and day >= $2::date and day < $3::date`,
		video.String(), dates(p)[0], dates(p)[1]).Scan(&r.Sessions); err != nil {
		return r, wrap("read retention", err)
	}

	r.Buckets = make([]int64, s.config.Rollup.RetentionBuckets)
	rows, err := s.db.QueryContext(ctx, `select bucket, sum(sessions)
		from analytics.retention_daily where video_id = $1 and day >= $2::date and day < $3::date
		group by bucket`, video.String(), dates(p)[0], dates(p)[1])
	if err != nil {
		return r, wrap("read retention", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			bucket int
			n      int64
		)
		if err := rows.Scan(&bucket, &n); err != nil {
			return r, wrap("read retention", err)
		}
		if bucket >= 0 && bucket < len(r.Buckets) {
			r.Buckets[bucket] = n
		}
	}

	return r, wrap("read retention", rows.Err())
}

// dates are a period's bounds as dates, the first inclusive and the second
// not, so that a date column is compared without a time zone in between.
func dates(p models.Period) [2]string {
	return [2]string{p.Start().Format(time.DateOnly), p.End().Format(time.DateOnly)}
}

// counts reads labelled view counts, most viewed first.
func (s *Service) counts(ctx context.Context, query string, args ...any) ([]models.Count, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrap("read counts", err)
	}
	defer func() { _ = rows.Close() }()

	var out []models.Count
	for rows.Next() {
		var c models.Count
		if err := rows.Scan(&c.Label, &c.Views); err != nil {
			return nil, wrap("read counts", err)
		}
		out = append(out, c)
	}

	return out, wrap("read counts", rows.Err())
}

// TrafficSources are a video's views by where they came from.
func (s *Service) TrafficSources(
	ctx context.Context,
	video uuid.UUID,
	p models.Period,
) ([]models.Count, error) {
	return s.counts(ctx, `select source, sum(views) from analytics.traffic_daily
		where video_id = $1 and day >= $2::date and day < $3::date
		group by source order by 2 desc, 1`, video.String(), dates(p)[0], dates(p)[1])
}

// Demographics are a video's views by country and by device.
func (s *Service) Demographics(
	ctx context.Context,
	video uuid.UUID,
	p models.Period,
) (models.Demographics, error) {
	var d models.Demographics
	query := `select value, sum(views) from analytics.demographic_daily
		where video_id = $1 and day >= $2::date and day < $3::date and dimension = $4
		group by value order by 2 desc, 1`

	var err error
	from, to := dates(p)[0], dates(p)[1]
	if d.Geography, err = s.counts(ctx, query, video.String(), from, to, "country"); err != nil {
		return d, err
	}
	d.Device, err = s.counts(ctx, query, video.String(), from, to, "device")

	return d, err
}

// realtimeBuckets is the realtime window of a channel's videos.
const realtimeBuckets = `select r.video_id, r.bucket, r.views, r.watch_seconds
	from analytics.realtime_views r
	left join analytics.videos v on v.video_id = r.video_id
	where coalesce(r.channel_id, v.channel_id) = $1 and r.bucket >= $2
		and v.deleted_at is null`

// ChannelRealtime is a channel's near-real-time window: the last 48 hours,
// at the window's granularity, and its most viewed videos.
func (s *Service) ChannelRealtime(ctx context.Context, channel uuid.UUID) (models.Realtime, error) {
	out := models.Realtime{WindowHours: int32(s.config.Realtime.Window / time.Hour)}

	rows, err := s.db.QueryContext(ctx, realtimeBuckets, channel.String(),
		s.clock().Add(-s.config.Realtime.Window))
	if err != nil {
		return out, wrap("read realtime", err)
	}
	defer func() { _ = rows.Close() }()

	points := map[time.Time]*models.Point{}
	videos := map[uuid.UUID]*models.VideoPerformance{}
	for rows.Next() {
		var (
			video   uuid.UUID
			bucket  time.Time
			views   int64
			watched int64
		)
		if err := rows.Scan(pg.UUID(&video), &bucket, &views, &watched); err != nil {
			return out, wrap("read realtime", err)
		}
		bucket = bucket.UTC()
		if points[bucket] == nil {
			points[bucket] = &models.Point{At: bucket}
		}
		points[bucket].Views += views
		points[bucket].WatchSeconds += float64(watched)
		if videos[video] == nil {
			videos[video] = &models.VideoPerformance{VideoID: video}
		}
		videos[video].Totals.Views += views
		videos[video].Totals.WatchSeconds += float64(watched)
		out.Totals.Views += views
		out.Totals.WatchSeconds += float64(watched)
	}
	if err := rows.Err(); err != nil {
		return out, wrap("read realtime", err)
	}

	for _, pt := range points {
		out.Series = append(out.Series, *pt)
	}
	sort.Slice(out.Series, func(i, j int) bool { return out.Series[i].At.Before(out.Series[j].At) })
	for _, v := range videos {
		out.TopVideos = append(out.TopVideos, *v)
	}
	sort.Slice(out.TopVideos, func(i, j int) bool {
		a, b := out.TopVideos[i], out.TopVideos[j]
		if a.Totals.Views != b.Totals.Views {
			return a.Totals.Views > b.Totals.Views
		}
		return a.VideoID.Compare(b.VideoID) < 0
	})
	out.TopVideos = out.TopVideos[:min(len(out.TopVideos), topVideos)]

	return out, nil
}

// topVideos is how many videos a realtime report lists.
const topVideos = 10

// RealtimeViews counts each video's views in the realtime window. Every
// requested video is present, with zero when it has none.
func (s *Service) RealtimeViews(
	ctx context.Context,
	videos []uuid.UUID,
) (map[uuid.UUID]int64, error) {
	out := make(map[uuid.UUID]int64, len(videos))
	for _, v := range videos {
		out[v] = 0
	}

	rows, err := s.db.QueryContext(ctx, `select video_id, sum(views) from analytics.realtime_views
		where video_id = any($1::uuid[]) and bucket >= $2 group by video_id`,
		pg.UUIDs(videos), s.clock().Add(-s.config.Realtime.Window))
	if err != nil {
		return nil, wrap("read realtime views", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			id uuid.UUID
			n  int64
		)
		if err := rows.Scan(pg.UUID(&id), &n); err != nil {
			return nil, wrap("read realtime views", err)
		}
		out[id] = n
	}

	return out, wrap("read realtime views", rows.Err())
}

// RealtimeWindow is the realtime window's reach.
func (s *Service) RealtimeWindow() time.Duration { return s.config.Realtime.Window }

// AuthorizeChannel lets a user see a channel's figures only if they own it.
// The owner is found with GetChannelForUser; a channel the user does not
// own is told apart from one that does not exist with GetChannels.
func (s *Service) AuthorizeChannel(ctx context.Context, user, channel uuid.UUID) error {
	res, err := s.ports.Users.GetChannelForUser(ctx,
		&userscontract.GetChannelForUserRequest{UserId: user.String()})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("%w: %w", models.ErrUnavailable, err)
	}
	if res.GetChannel().GetId() == channel.String() {
		return nil
	}

	found, err := s.ports.Users.GetChannels(ctx,
		&userscontract.GetChannelsRequest{ChannelIds: []string{channel.String()}})
	if err != nil {
		return fmt.Errorf("%w: %w", models.ErrUnavailable, err)
	}
	if _, ok := found.GetChannels()[channel.String()]; !ok {
		return models.ErrNotFound
	}

	return models.ErrForbidden
}

// AuthorizeVideo lets a user see a video's figures only if they own its
// channel, and returns the video for labelling the report.
func (s *Service) AuthorizeVideo(
	ctx context.Context,
	user, video uuid.UUID,
) (*videocontract.Video, error) {
	res, err := s.ports.Video.GetVideos(ctx,
		&videocontract.GetVideosRequest{VideoIds: []string{video.String()}})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", models.ErrUnavailable, err)
	}
	v, ok := res.GetVideos()[video.String()]
	if !ok {
		return nil, models.ErrNotFound
	}

	owner, err := s.ports.Users.GetChannelForUser(ctx,
		&userscontract.GetChannelForUserRequest{UserId: user.String()})
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, fmt.Errorf("%w: %w", models.ErrUnavailable, err)
	}
	if owner.GetChannel().GetId() != v.GetChannelId() {
		return nil, models.ErrForbidden
	}

	return v, nil
}

// Videos hydrates videos for a report's labels. It degrades: a failure
// leaves the labels out.
func (s *Service) Videos(ctx context.Context, ids []uuid.UUID) map[uuid.UUID]*videocontract.Video {
	out := map[uuid.UUID]*videocontract.Video{}
	if len(ids) == 0 {
		return out
	}

	raw := make([]string, len(ids))
	for i, id := range ids {
		raw[i] = id.String()
	}
	res, err := s.ports.Video.GetVideos(ctx, &videocontract.GetVideosRequest{VideoIds: raw})
	if err != nil {
		s.logger.WarnContext(ctx, "report rendered without video titles", "error", err)
		return out
	}
	for _, id := range ids {
		if v, ok := res.GetVideos()[id.String()]; ok {
			out[id] = v
		}
	}

	return out
}

var _ models.Reports = (*Service)(nil)
