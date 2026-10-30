package services

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// partitionPrefix names the raw store's daily partitions,
// raw_events_YYYYMMDD.
const partitionPrefix = "raw_events_"

func partitionName(day time.Time) string {
	return partitionPrefix + day.Format("20060102")
}

// Maintain keeps the raw store and the windows in shape, and returns how
// many partitions and rows it touched: it creates the day partitions that
// will be needed, drops those past retention — raw events are dropped by
// partition, never by DELETE — and prunes the realtime window and the
// hourly rollups past theirs.
func (s *Service) Maintain(ctx context.Context) (int, error) {
	created, err := s.EnsurePartitions(ctx)
	if err != nil {
		return created, err
	}

	dropped, err := s.DropExpiredPartitions(ctx)
	if err != nil {
		return created + dropped, err
	}

	pruned, err := s.PruneWindows(ctx)

	return created + dropped + pruned, err
}

// EnsurePartitions creates the day partitions from today to PartitionsAhead
// days on. A day whose rows already sit in the default partition cannot be
// given one; it is logged and left there, where it is still read.
func (s *Service) EnsurePartitions(ctx context.Context) (int, error) {
	today := s.clock().Truncate(24 * time.Hour)

	created := 0
	for i := range s.config.Raw.PartitionsAhead + 1 {
		day := today.AddDate(0, 0, i)
		name := partitionName(day)

		var exists bool
		if err := s.db.QueryRowContext(ctx,
			`select to_regclass('analytics.' || $1) is not null`, name).Scan(&exists); err != nil {
			return created, wrap("find partition", err)
		}
		if exists {
			continue
		}

		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(
			`create table if not exists analytics.%s partition of analytics.raw_events
			for values from ('%s') to ('%s')`,
			name, day.Format(time.RFC3339), day.AddDate(0, 0, 1).Format(time.RFC3339),
		)); err != nil {
			s.logger.WarnContext(ctx, "a raw event partition could not be created",
				"partition", name, "error", err)
			continue
		}
		created++
	}

	return created, nil
}

// DropExpiredPartitions drops every day partition wholly older than the raw
// retention window.
func (s *Service) DropExpiredPartitions(ctx context.Context) (int, error) {
	cutoff := s.clock().Add(-s.config.Raw.Retention)

	rows, err := s.db.QueryContext(ctx, `select c.relname from pg_inherits i
		join pg_class c on c.oid = i.inhrelid
		where i.inhparent = 'analytics.raw_events'::regclass`)
	if err != nil {
		return 0, wrap("list partitions", err)
	}

	var expired []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return 0, wrap("list partitions", err)
		}
		day, err := time.Parse("20060102", strings.TrimPrefix(name, partitionPrefix))
		if err != nil || !strings.HasPrefix(name, partitionPrefix) {
			continue
		}
		if !day.AddDate(0, 0, 1).After(cutoff) {
			expired = append(expired, name)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, wrap("list partitions", err)
	}

	for i, name := range expired {
		if _, err := s.db.ExecContext(ctx, `drop table if exists analytics.`+name); err != nil {
			return i, wrap("drop partition "+name, err)
		}
	}

	return len(expired), nil
}

// PruneWindows discards the realtime window past its reach, hourly rollups
// past their retention — those periods are served daily — and the
// bookkeeping of clean windows no longer kept.
func (s *Service) PruneWindows(ctx context.Context) (int, error) {
	now := s.clock()
	realtime := now.Add(-s.config.Realtime.Window)
	hourly := now.Add(-s.config.Rollup.HourlyRetention)
	raw := now.Add(-s.config.Raw.Retention)

	pruned := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, st := range []struct {
			sql string
			arg time.Time
		}{
			{`delete from analytics.realtime_views where bucket < $1`, realtime},
			{`delete from analytics.video_hourly where hour < $1`, hourly},
			{`delete from analytics.channel_hourly where hour < $1`, hourly},
			{`delete from analytics.rollup_windows
				where kind = 'hour' and window_start < $1 and version = rolled_version`, hourly},
			{`delete from analytics.rollup_windows
				where kind = 'day' and window_start < $1 and version = rolled_version`, raw},
		} {
			res, err := tx.ExecContext(ctx, st.sql, st.arg)
			if err != nil {
				return wrap("prune windows", err)
			}
			n, _ := res.RowsAffected()
			pruned += int(n)
		}

		return nil
	})

	return pruned, err
}
