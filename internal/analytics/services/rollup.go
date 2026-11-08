package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
)

// window is a claimed rollup window.
type window struct {
	kind       models.Granularity
	start      time.Time
	version    int64
	dirtiedAt  *time.Time
	leaseUntil time.Time
}

func (w window) end() time.Time {
	if w.kind == models.Hour {
		return w.start.Add(time.Hour)
	}

	return w.start.AddDate(0, 0, 1)
}

// Rollup recomputes up to a batch of dirty windows and returns how many it
// rolled. Windows are claimed with a lease under SKIP LOCKED, so instances
// share the work, and each is recomputed whole in its own transaction:
// late events are absorbed by the next recomputation rather than by a
// correction that must be applied exactly once. A window is rolled at most
// once per HourlyEvery or DailyEvery, so the current day is not rescanned on
// every tick.
func (s *Service) Rollup(ctx context.Context) (int, error) {
	windows, err := s.claimWindows(ctx)
	if err != nil {
		return 0, err
	}

	rolled := 0
	var errs []error
	for _, w := range windows {
		if err := s.rollWindow(ctx, w); err != nil {
			errs = append(errs, err)
			continue
		}
		rolled++
	}

	return rolled, errors.Join(errs...)
}

func (s *Service) claimWindows(ctx context.Context) ([]window, error) {
	now := s.clock()
	lease := now.Add(s.config.Rollup.Lease)

	rows, err := s.db.QueryContext(ctx, `with candidate as (
			select kind, window_start from analytics.rollup_windows
			where version > rolled_version
				and (lease_until is null or lease_until < $1)
				and coalesce(rolled_at, '-infinity') <= $1 - case kind
					when 'hour' then $2::interval else $3::interval end
			order by window_start limit $4
			for update skip locked
		)
		update analytics.rollup_windows w set lease_until = $5
		from candidate where w.kind = candidate.kind and w.window_start = candidate.window_start
		returning w.kind, w.window_start, w.version, w.dirtied_at`,
		now, interval(s.config.Rollup.HourlyEvery), interval(s.config.Rollup.DailyEvery),
		s.config.Rollup.Batch, lease)
	if err != nil {
		return nil, wrap("claim rollup windows", err)
	}
	defer func() { _ = rows.Close() }()

	var out []window
	for rows.Next() {
		w := window{leaseUntil: lease}
		var kind string
		if err := rows.Scan(&kind, &w.start, &w.version, &w.dirtiedAt); err != nil {
			return nil, wrap("claim rollup windows", err)
		}
		w.kind = models.Granularity(kind)
		w.start = w.start.UTC()
		out = append(out, w)
	}

	return out, wrap("claim rollup windows", rows.Err())
}

// rollWindow recomputes one window and records the version it covered. A
// version bumped meanwhile leaves the window dirty for the next pass.
func (s *Service) rollWindow(ctx context.Context, w window) error {
	start := time.Now()
	stage := metric.WithAttributes(attribute.String("stage", string(w.kind)))

	err := s.inTx(ctx, func(tx *sql.Tx) error {
		statements := daily
		if w.kind == models.Hour {
			statements = hourly
		}

		p := params{
			start: w.start, end: w.end(), gap: s.config.Heartbeat.MaxGap.Seconds(),
			buckets:     s.config.Rollup.RetentionBuckets,
			attribution: interval(s.config.Rollup.AttributionWindow),
		}
		for _, st := range statements {
			if _, err := tx.ExecContext(ctx, st.sql, st.args(p)...); err != nil {
				return wrap("roll up "+string(w.kind)+" "+w.start.Format(time.RFC3339), err)
			}
		}

		_, err := tx.ExecContext(ctx, `update analytics.rollup_windows set
				rolled_version = greatest(rolled_version, $3), rolled_at = $4::timestamptz,
				lease_until = null,
				dirtied_at = case when version > $3 then $4::timestamptz else null end
			where kind = $1 and window_start = $2`,
			string(w.kind), w.start, w.version, s.clock())

		return wrap("record rollup", err)
	})
	if err != nil {
		return err
	}

	analytics.RollupDuration.Record(ctx, time.Since(start).Seconds(), stage)
	if w.dirtiedAt != nil {
		analytics.RollupLag.Record(ctx, s.clock().Sub(*w.dirtiedAt).Seconds(), stage)
	}

	return nil
}

// params are what the rollup statements are parameterised by.
type params struct {
	start, end  time.Time
	gap         float64
	buckets     int
	attribution string
}

// statement is one step of a rollup, with the parameters it takes.
type statement struct {
	sql  string
	args func(p params) []any
}

// Every statement takes the window's bounds as $1 and $2; some take one
// more parameter as $3.
func bounds(p params) []any      { return []any{p.start, p.end} }
func withGap(p params) []any     { return []any{p.start, p.end, p.gap} }
func withBuckets(p params) []any { return []any{p.start, p.end, p.buckets} }
func withWindow(p params) []any  { return []any{p.start, p.end, p.attribution} }

// watch credits each playing interval between two consecutive samples of a
// session to the later one, capped at $3 seconds, so a session's watch time
// does not depend on where window boundaries fall.
const watch = `
watch as (
	select video_id, sum(least(extract(epoch from occurred_at - prev_at), $3::float8)) as seconds
	from (
		select video_id, occurred_at,
			lag(occurred_at) over w as prev_at, lag(playing) over w as prev_playing
		from analytics.raw_events
		where kind = 'heartbeat' and session_id is not null and video_id is not null
			and occurred_at >= $1::timestamptz - make_interval(secs => $3::float8)
			and occurred_at < $2
		window w as (partition by session_id order by occurred_at, event_id, seq)
	) h
	where occurred_at >= $1 and prev_playing
	group by video_id
)`

// counters sums every non-heartbeat event about a video.
const counters = `
counters as (
	select video_id,
		count(*) filter (where kind = 'view') as views,
		coalesce(sum(likes) filter (where kind = 'rating'), 0) as likes,
		coalesce(sum(dislikes) filter (where kind = 'rating'), 0) as dislikes,
		count(*) filter (where kind = 'comment')
			- count(*) filter (where kind = 'uncomment') as comments,
		count(*) filter (where kind = 'impression') as impressions,
		count(*) filter (where kind in ('thumbnail-click', 'card-click')) as clicks,
		count(*) filter (where kind = 'share') as shares,
		(array_agg(channel_id) filter (where channel_id is not null))[1] as channel_id
	from analytics.raw_events
	where occurred_at >= $1 and occurred_at < $2 and video_id is not null
		and kind <> 'heartbeat'
	group by video_id
)`

// subscribers counts gains and losses per channel.
const subscribers = `
	select channel_id, %s, count(*) filter (where kind = 'subscribe'),
		count(*) filter (where kind = 'unsubscribe')
	from analytics.raw_events
	where occurred_at >= $1 and occurred_at < $2 and channel_id is not null
		and kind in ('subscribe', 'unsubscribe')
	group by channel_id`

// wipe deletes a rollup table's rows for the window starting at $1.
func wipe(table, column, start string) statement {
	return statement{
		sql:  `delete from analytics.` + table + ` where ` + column + ` = ` + start,
		args: func(p params) []any { return []any{p.start} },
	}
}

// day is the window's date, in UTC whatever the session's time zone.
const day = `($1::timestamptz at time zone 'UTC')::date`

var hourly = []statement{
	wipe("video_hourly", "hour", "$1"),
	{`insert into analytics.video_hourly (video_id, hour, channel_id, views, watch_seconds, likes,
		dislikes, comments, impressions, clicks, shares)
	with ` + watch + `, ` + counters + `
	select coalesce(c.video_id, w.video_id), $1, coalesce(v.channel_id, c.channel_id),
		coalesce(c.views, 0), coalesce(w.seconds, 0), coalesce(c.likes, 0),
		coalesce(c.dislikes, 0), coalesce(c.comments, 0), coalesce(c.impressions, 0),
		coalesce(c.clicks, 0), coalesce(c.shares, 0)
	from counters c full join watch w on w.video_id = c.video_id
	left join analytics.videos v on v.video_id = coalesce(c.video_id, w.video_id)`, withGap},
	wipe("channel_hourly", "hour", "$1"),
	{`insert into analytics.channel_hourly (channel_id, hour, subscribers_gained,
		subscribers_lost)` + fmt.Sprintf(subscribers, "$1"), bounds},
}

var daily = []statement{
	wipe("video_daily", "day", day),
	{`insert into analytics.video_daily (video_id, day, channel_id, views, watch_seconds, likes,
		dislikes, comments, impressions, clicks, shares, sessions)
	with ` + watch + `, ` + counters + `, sessions as (
		select video_id, count(distinct session_id) as n from analytics.raw_events
		where kind = 'heartbeat' and playing and occurred_at >= $1 and occurred_at < $2
			and video_id is not null
		group by video_id
	)
	select ids.video_id, ` + day + `, coalesce(v.channel_id, c.channel_id),
		coalesce(c.views, 0), coalesce(w.seconds, 0), coalesce(c.likes, 0),
		coalesce(c.dislikes, 0), coalesce(c.comments, 0), coalesce(c.impressions, 0),
		coalesce(c.clicks, 0), coalesce(c.shares, 0), coalesce(n.n, 0)
	from (
		select video_id from counters union select video_id from watch
		union select video_id from sessions
	) ids
	left join counters c on c.video_id = ids.video_id
	left join watch w on w.video_id = ids.video_id
	left join sessions n on n.video_id = ids.video_id
	left join analytics.videos v on v.video_id = ids.video_id`, withGap},
	wipe("channel_daily", "day", day),
	{`insert into analytics.channel_daily (channel_id, day, subscribers_gained,
		subscribers_lost)` + fmt.Sprintf(subscribers, day), bounds},
	wipe("retention_daily", "day", day),
	// Each playing sample lands in the bucket its position falls in, of $3;
	// a bucket's figure is the distinct sessions that played through it.
	{`insert into analytics.retention_daily (video_id, day, bucket, sessions)
	select h.video_id, ` + day + `,
		least(floor(h.position_seconds / v.duration_seconds * $3::int), $3::int - 1)::smallint,
		count(distinct h.session_id)
	from analytics.raw_events h
	join analytics.videos v on v.video_id = h.video_id and v.duration_seconds > 0
	where h.kind = 'heartbeat' and h.playing and h.position_seconds >= 0
		and h.occurred_at >= $1 and h.occurred_at < $2
	group by 1, 3`, withBuckets},
	wipe("traffic_daily", "day", day),
	// A view came from the surface of the viewer's most recent click on the
	// video within the attribution window $3, and from outside otherwise.
	{`insert into analytics.traffic_daily (video_id, day, source, views)
	with views as (
		select event_id, video_id, user_id, client_id, occurred_at from analytics.raw_events
		where kind = 'view' and video_id is not null and occurred_at >= $1 and occurred_at < $2
	), clicks as (
		select video_id, user_id, client_id, label, occurred_at from analytics.raw_events
		where kind in ('thumbnail-click', 'card-click') and video_id is not null
			and label is not null
			and occurred_at >= $1::timestamptz - $3::interval and occurred_at < $2
	), attributed as (
		select distinct on (v.event_id) v.video_id, c.label
		from views v
		left join clicks c on c.video_id = v.video_id
			and c.occurred_at <= v.occurred_at and c.occurred_at >= v.occurred_at - $3::interval
			and ((v.user_id is not null and c.user_id = v.user_id)
				or (v.client_id is not null and c.client_id = v.client_id))
		order by v.event_id, c.occurred_at desc nulls last
	)
	select video_id, ` + day + `, coalesce(label, '` + string(models.SourceExternal) + `'), count(*)
	from attributed
	group by 1, 3`, withWindow},
	wipe("demographic_daily", "day", day),
	// A view's geography and device are its session's, from the session's
	// start, which may fall on the day before.
	{`insert into analytics.demographic_daily (video_id, day, dimension, value, views)
	with views as (
		select video_id, session_id from analytics.raw_events
		where kind = 'view' and video_id is not null and occurred_at >= $1 and occurred_at < $2
	), sessions as (
		select distinct on (session_id) session_id, label as country, device
		from analytics.raw_events
		where kind = 'session' and session_id is not null
			and occurred_at >= $1::timestamptz - interval '1 day' and occurred_at < $2
		order by session_id, occurred_at
	), joined as (
		select v.video_id, coalesce(s.country, 'unknown') as country,
			coalesce(s.device, 'unknown') as device
		from views v left join sessions s on s.session_id = v.session_id
	)
	select video_id, ` + day + `, 'country', country, count(*) from joined group by 1, 4
	union all
	select video_id, ` + day + `, 'device', device, count(*) from joined group by 1, 4`, bounds},
}
