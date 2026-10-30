package services_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	at "github.com/franco-grobler/streamy-backend/internal/analytics/analyticstest"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
)

func partitions(t *testing.T, e *at.Env) int64 {
	t.Helper()
	return e.Count(t, `select count(*) from pg_inherits
		where inhparent = 'analytics.raw_events'::regclass`)
}

// Day partitions are created ahead, events land in them, expired ones are
// dropped whole, and the windows are pruned.
func TestMaintenance(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()
	assert.Equal(t, int64(1), partitions(t, e), "only the default")

	n, err := e.Service.Maintain(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, e.Config.Raw.PartitionsAhead+1)
	assert.Equal(t, int64(e.Config.Raw.PartitionsAhead+2), partitions(t, e))

	again, err := e.Service.EnsurePartitions(ctx)
	require.NoError(t, err)
	assert.Zero(t, again, "idempotent")

	video := uuid.NewV7()
	view(t, e, video, at.Start)
	assert.Equal(t, int64(1), e.Count(t,
		`select count(*) from analytics.raw_events_20261028`), "routed to its day")

	// An event beyond the partitions made lands in the default partition,
	// and stops that day being given one of its own.
	e.Ingest(t, playbackcontract.SubjectViewRecorded, &playbackcontract.PlaybackViewRecorded{
		VideoId:    video.String(),
		OccurredAt: timestamppb.New(at.Start.AddDate(0, 0, 5)),
	})
	assert.Equal(t, int64(1), e.Count(t, `select count(*) from analytics.raw_events_default`))
	e.Clock.Advance(5 * 24 * time.Hour)
	_, err = e.Service.EnsurePartitions(ctx)
	require.NoError(t, err, "a day that cannot be partitioned is logged, not fatal")
	e.RollAll(t)

	// Past retention, partitions go and the windows are pruned.
	e.Clock.Advance(e.Config.Raw.Retention)
	dropped, err := e.Service.DropExpiredPartitions(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, dropped, 4)
	assert.Equal(t, int64(0), e.Count(t, `select count(*) from pg_class
		where relname = 'raw_events_20261028'`))

	pruned, err := e.Service.PruneWindows(ctx)
	require.NoError(t, err)
	assert.Positive(t, pruned)
	assert.Equal(t, int64(0), e.Count(t, `select count(*) from analytics.realtime_views`))
	assert.Equal(t, int64(0), e.Count(t, `select count(*) from analytics.video_hourly`))
	assert.Equal(t, int64(2), e.Count(t, `select count(*) from analytics.video_daily`),
		"daily rollups are kept indefinitely")
}

func TestMaintenanceFailures(t *testing.T) {
	e := at.New(t)
	ctx := t.Context()
	e.Exec(t, `drop table analytics.realtime_views`)
	_, err := e.Service.Maintain(ctx)
	require.Error(t, err)

	e.Exec(t, `drop table analytics.raw_events`)
	_, err = e.Service.Maintain(ctx)
	require.Error(t, err)
	_, err = e.Service.DropExpiredPartitions(ctx)
	require.Error(t, err)
}
