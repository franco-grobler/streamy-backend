package services_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	at "github.com/franco-grobler/streamy-backend/internal/analytics/analyticstest"
	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
	playbackcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
)

// heartbeatRows are n samples spread over sessions of ten, as a batch of
// heartbeat messages would decode to.
func heartbeatRows(n int, start time.Time) []models.Row {
	rows := make([]models.Row, n)
	event := uuid.NewV7()
	var session, video uuid.UUID
	for i := range rows {
		if i%10 == 0 {
			event, session, video = uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		}
		position, playing := float64(i%10)*10, i%7 != 0
		rows[i] = models.Row{
			EventID: event, Seq: int32(i % 10), Kind: models.KindHeartbeat,
			OccurredAt: start.Add(time.Duration(i) * time.Millisecond),
			SessionID:  &session, VideoID: &video, Position: &position, Playing: &playing,
			Label: "720p",
		}
	}

	return rows
}

// BenchmarkIngestHeartbeats measures the ingest statement alone at
// different batch sizes. rows=1 is what per-event inserts would cost; the
// larger sizes are what the buffer achieves under load.
func BenchmarkIngestHeartbeats(b *testing.B) {
	for _, size := range []int{1, 10, 100, 1000, 2000, 5000} {
		b.Run(fmt.Sprintf("rows=%d", size), func(b *testing.B) {
			e := at.New(b)
			ctx := context.Background()
			_, err := e.Service.EnsurePartitions(ctx)
			if err != nil {
				b.Fatal(err)
			}

			batches := make([][]models.Row, b.N)
			for i := range batches {
				batches[i] = heartbeatRows(size, at.Start)
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, _, err := e.Service.Ingest(ctx, batches[i]); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()

			b.ReportMetric(float64(size*b.N)/b.Elapsed().Seconds(), "rows/s")
		})
	}
}

// BenchmarkIngestPipeline measures the path a heartbeat message takes from
// the bus: decode, submit to the buffer, wait for the group-committed
// flush. Concurrent deliveries share flushes, which is what keeps the
// database from being the bottleneck.
func BenchmarkIngestPipeline(b *testing.B) {
	for _, perMessage := range []int{1, 10, 50} {
		b.Run(fmt.Sprintf("heartbeats=%d", perMessage), func(b *testing.B) {
			e := at.New(b)
			ctx := context.Background()
			if _, err := e.Service.EnsurePartitions(ctx); err != nil {
				b.Fatal(err)
			}
			handler := e.Service.IngestHandlers()[playbackcontract.SubjectHeartbeatRecorded]

			var rows atomic.Int64
			b.SetParallelism(8)
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					msg := e.Message(
						b,
						playbackcontract.SubjectHeartbeatRecorded,
						heartbeats(
							uuid.NewV7(),
							uuid.NewV7(),
							at.Start,
							time.Second,
							perMessage,
							nil,
						),
					)
					if err := handler(ctx, msg); err != nil {
						b.Error(err)
						return
					}
					rows.Add(int64(perMessage))
				}
			})
			b.StopTimer()

			b.ReportMetric(float64(rows.Load())/b.Elapsed().Seconds(), "rows/s")
		})
	}
}
