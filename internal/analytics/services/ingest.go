package services

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/lib/pq"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// submission is one message's rows waiting for a flush. done is nil for a
// submission nobody waits on, such as a beacon batch.
type submission struct {
	subject  string
	occurred time.Time
	rows     []models.Row
	done     chan error
}

// Submit hands rows to the ingest buffer and waits until they are
// committed, so the bus acknowledges a message only once it is persisted:
// a crash loses nothing, it causes a redelivery, which the raw store's key
// absorbs. A full buffer blocks, which is backpressure on the bus rather
// than loss.
func (s *Service) Submit(
	ctx context.Context,
	subject string,
	occurred time.Time,
	rows []models.Row,
) error {
	if len(rows) == 0 {
		return nil
	}

	sub := &submission{subject: subject, occurred: occurred, rows: rows, done: make(chan error, 1)}
	select {
	case <-s.stopped:
		return models.ErrStopped
	default:
	}
	select {
	case s.queue <- sub:
	case <-s.stopped:
		return models.ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	}

	select {
	case err := <-sub.done:
		return err
	case <-s.stopped:
		// Refused, or queued after the buffer stopped draining.
		return models.ErrStopped
	case <-ctx.Done():
		// The rows may still be written; a redelivery is deduplicated.
		return ctx.Err()
	}
}

// Offer hands rows to the buffer without waiting, and reports whether it
// took them. It is for beacons, which are accepted rather than persisted
// synchronously.
func (s *Service) Offer(subject string, rows []models.Row) bool {
	sub := &submission{subject: subject, occurred: s.clock(), rows: rows}
	select {
	case <-s.stopped:
		return false
	default:
	}
	select {
	case s.queue <- sub:
		return true
	default:
		return false
	}
}

// RunIngest drains the buffer until ctx ends. It waits for the first
// submission, gathers what else arrives within the linger or is already
// waiting, up to the row cap, and writes it all in one flush. With no
// linger it is group commit: under load each flush takes everything that
// queued during the last, and when idle a lone event is not delayed.
func (s *Service) RunIngest(ctx context.Context) {
	defer s.stop.Do(func() { close(s.stopped) })

	for {
		if ctx.Err() != nil {
			s.refuseQueued()
			return
		}

		var first *submission
		select {
		case <-ctx.Done():
			s.refuseQueued()
			return
		case first = <-s.queue:
		}

		batch := []*submission{first}
		n := len(first.rows)

		if linger := s.config.Ingest.Linger; linger > 0 && n < s.config.Ingest.MaxRows {
			timer := time.NewTimer(linger)
		gather:
			for n < s.config.Ingest.MaxRows {
				select {
				case sub := <-s.queue:
					batch = append(batch, sub)
					n += len(sub.rows)
				case <-timer.C:
					break gather
				}
			}
			timer.Stop()
		}
	waiting:
		for n < s.config.Ingest.MaxRows {
			select {
			case sub := <-s.queue:
				batch = append(batch, sub)
				n += len(sub.rows)
			default:
				break waiting
			}
		}

		err := s.flush(context.WithoutCancel(ctx), batch)
		if err != nil {
			s.logger.ErrorContext(ctx, "ingest flush failed; its messages will be redelivered",
				"rows", n, "error", err)
		}
		for _, sub := range batch {
			if sub.done != nil {
				sub.done <- err
			} else if err != nil {
				analytics.IngestDropped.Add(ctx, int64(len(sub.rows)),
					metric.WithAttributes(attribute.String("subject", sub.subject)))
			}
		}
	}
}

// refuseQueued answers everything still queued when the buffer stops, so
// no submitter waits for a flush that will not come.
func (s *Service) refuseQueued() {
	for {
		select {
		case sub := <-s.queue:
			if sub.done != nil {
				sub.done <- models.ErrStopped
			}
		default:
			return
		}
	}
}

// flush writes a batch of submissions and records the ingest metrics.
func (s *Service) flush(ctx context.Context, batch []*submission) error {
	var rows []models.Row
	for _, sub := range batch {
		rows = append(rows, sub.rows...)
	}

	_, late, err := s.Ingest(ctx, rows)
	if err != nil {
		return err
	}

	now := s.now()
	analytics.IngestBatchSize.Record(ctx, int64(len(rows)))
	if late > 0 {
		analytics.LateEvents.Add(ctx, late)
	}
	for _, sub := range batch {
		subject := metric.WithAttributes(attribute.String("subject", sub.subject))
		analytics.IngestRate.Add(ctx, int64(len(sub.rows)), subject)
		analytics.IngestLag.Record(ctx, now.Sub(sub.occurred).Seconds(), subject)
	}
	return nil
}

// ingest is the one statement that persists raw events. In one round trip
// it inserts the rows, skipping any already stored, so a redelivered event
// is not counted twice; adds what was new to the realtime window; and bumps
// the version of every hourly and daily rollup window the new rows fall in,
// so the rollup worker recomputes them. Windows are bumped in key order so
// that concurrent flushes take their locks in the same order.
//
// It returns how many rows were new, and how many of those fell in an hour
// that had already been rolled up after it closed: late events.
const ingest = `
with input as (
	select * from unnest(
		$1::uuid[], $2::int[], $3::text[], $4::timestamptz[], $5::uuid[], $6::uuid[],
		$7::uuid[], $8::uuid[], $9::text[], $10::text[], $11::text[], $12::float8[],
		$13::bool[], $14::int2[], $15::int2[], $16::int4[]
	) as x (event_id, seq, kind, occurred_at, video_id, channel_id, user_id, session_id,
		client_id, label, device, position_seconds, playing, likes, dislikes, amount)
), ins as (
	insert into analytics.raw_events (
		event_id, seq, kind, occurred_at, received_at, video_id, channel_id, user_id,
		session_id, client_id, label, device, position_seconds, playing, likes, dislikes,
		amount
	)
	select event_id, seq, kind, occurred_at, $17, video_id, channel_id, user_id, session_id,
		nullif(client_id, ''), nullif(label, ''), nullif(device, ''), position_seconds,
		playing, likes, dislikes, amount
	from input
	on conflict do nothing
	returning kind, occurred_at, video_id, channel_id, playing
), realtime as (
	insert into analytics.realtime_views as r (
		video_id, bucket, channel_id, views, watch_seconds, updated_at
	)
	select video_id,
		date_bin($18::interval, occurred_at, timestamptz '2000-01-01 00:00:00+00'),
		(array_agg(channel_id) filter (where channel_id is not null))[1],
		count(*) filter (where kind = 'view'),
		count(*) filter (where kind = 'heartbeat' and playing) * $19::bigint,
		$17
	from ins
	where video_id is not null and kind in ('view', 'heartbeat') and occurred_at >= $20
	group by 1, 2 order by 1, 2
	on conflict (video_id, bucket) do update set
		views = r.views + excluded.views,
		watch_seconds = r.watch_seconds + excluded.watch_seconds,
		channel_id = coalesce(r.channel_id, excluded.channel_id),
		updated_at = excluded.updated_at
), windows as (
	insert into analytics.rollup_windows as w (kind, window_start, version, dirtied_at)
	select k, s, 1, $17 from (
		select 'hour' as k, date_trunc('hour', occurred_at, 'UTC') as s from ins
		union select 'day', date_trunc('day', occurred_at, 'UTC') from ins
	) x
	order by 1, 2
	on conflict (kind, window_start) do update set
		version = w.version + 1,
		dirtied_at = case when w.version = w.rolled_version then excluded.dirtied_at
			else w.dirtied_at end
	returning kind, window_start, rolled_at
)
select (select count(*) from ins),
	(select count(*) from ins
		join windows w on w.kind = 'hour'
			and w.window_start = date_trunc('hour', ins.occurred_at, 'UTC')
		where w.rolled_at >= w.window_start + interval '1 hour')`

// Ingest writes rows in one statement and returns how many were new and how
// many of those were late. It is what a flush runs, and is exported for
// tests and benchmarks that bypass the buffer.
func (s *Service) Ingest(ctx context.Context, rows []models.Row) (written, late int64, err error) {
	if len(rows) == 0 {
		return 0, 0, nil
	}

	n := len(rows)
	var (
		ids        = make([]uuid.UUID, n)
		seqs       = make(pq.Int32Array, n)
		kinds      = make(pq.StringArray, n)
		times      = make(timestamps, n)
		videos     = make(nullUUIDs, n)
		channels   = make(nullUUIDs, n)
		users      = make(nullUUIDs, n)
		sessions   = make(nullUUIDs, n)
		clients    = make(pq.StringArray, n)
		labels     = make(pq.StringArray, n)
		devices    = make(pq.StringArray, n)
		positions  = make(nullFloats, n)
		playing    = make(nullBools, n)
		likes      = make(nullInts[int16], n)
		dislikes   = make(nullInts[int16], n)
		amounts    = make(nullInts[int32], n)
		windowFrom = s.clock().Add(-s.config.Realtime.Window)
	)
	for i, r := range rows {
		ids[i], seqs[i], kinds[i], times[i] = r.EventID, r.Seq, string(r.Kind), r.OccurredAt
		videos[i], channels[i], users[i], sessions[i] = r.VideoID, r.ChannelID, r.UserID, r.SessionID
		clients[i], labels[i], devices[i] = r.ClientID, r.Label, r.Device
		positions[i], playing[i] = r.Position, r.Playing
		likes[i], dislikes[i], amounts[i] = r.Likes, r.Dislikes, r.Amount
	}

	// A large batch's estimated cost crosses Postgres' JIT threshold, and
	// compiling the plan costs more than running it; the statement is
	// simple enough that JIT never pays for itself here.
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `set local jit = off`); err != nil {
			return err
		}

		return tx.QueryRowContext(ctx, ingest,
			pg.UUIDs(ids), seqs, kinds, times, videos, channels, users, sessions,
			clients, labels, devices, positions, playing, likes, dislikes, amounts,
			s.clock(), interval(s.config.Realtime.Bucket),
			int64(s.config.Heartbeat.Interval/time.Second), windowFrom,
		).Scan(&written, &late)
	})

	return written, late, wrap("ingest", err)
}

// interval renders a duration as a Postgres interval.
func interval(d time.Duration) string {
	return strconv.FormatInt(d.Microseconds(), 10) + " microseconds"
}

// The array encoders below render Go slices as Postgres array literals with
// NULL elements, which the pq array types cannot express. They are on the
// ingest path, so they build one string with no reflection.

type nullUUIDs []*uuid.UUID

// Value implements driver.Valuer.
func (a nullUUIDs) Value() (driver.Value, error) {
	return literal(len(a), func(b *strings.Builder, i int) bool {
		if a[i] == nil {
			return false
		}
		b.WriteString(a[i].String())
		return true
	}), nil
}

type nullFloats []*float64

// Value implements driver.Valuer.
func (a nullFloats) Value() (driver.Value, error) {
	return literal(len(a), func(b *strings.Builder, i int) bool {
		if a[i] == nil {
			return false
		}
		b.WriteString(strconv.FormatFloat(*a[i], 'g', -1, 64))
		return true
	}), nil
}

type nullBools []*bool

// Value implements driver.Valuer.
func (a nullBools) Value() (driver.Value, error) {
	return literal(len(a), func(b *strings.Builder, i int) bool {
		if a[i] == nil {
			return false
		}
		b.WriteString(strconv.FormatBool(*a[i]))
		return true
	}), nil
}

type nullInts[T int16 | int32] []*T

// Value implements driver.Valuer.
func (a nullInts[T]) Value() (driver.Value, error) {
	return literal(len(a), func(b *strings.Builder, i int) bool {
		if a[i] == nil {
			return false
		}
		b.WriteString(strconv.FormatInt(int64(*a[i]), 10))
		return true
	}), nil
}

type timestamps []time.Time

// Value implements driver.Valuer.
func (a timestamps) Value() (driver.Value, error) {
	return literal(len(a), func(b *strings.Builder, i int) bool {
		b.WriteByte('"')
		b.WriteString(a[i].UTC().Format("2006-01-02 15:04:05.999999Z07:00"))
		b.WriteByte('"')
		return true
	}), nil
}

// literal builds {e0,e1,...}, writing NULL where element reports false.
func literal(n int, element func(b *strings.Builder, i int) bool) string {
	var b strings.Builder
	b.Grow(n * 40)
	b.WriteByte('{')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		if !element(&b, i) {
			b.WriteString("NULL")
		}
	}
	b.WriteByte('}')

	return b.String()
}
