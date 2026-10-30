package services_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
	"github.com/franco-grobler/streamy-backend/internal/search/searchtest"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// collect reads every metric the reader has, by name.
func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Aggregation {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	out := map[string]metricdata.Aggregation{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m.Data
		}
	}

	return out
}

// The metrics docs/design/search.md names are recorded, and the staleness
// gauge reports the age of an event while it is being applied.
func TestMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })

	e := searchtest.New(t)
	id := e.PublishVideo(t, uuid.NewV7(), "Metric video", "")

	// While a delayed event is applied, its age is the staleness. It is newer
	// than the publication, so it is applied rather than discarded.
	e.Clock.Advance(2 * time.Minute)
	var during float64
	e.Video.SetOnGet(func() {
		g, ok := collect(t, reader)["streamy.search.index.staleness"].(metricdata.Gauge[float64])
		if ok && len(g.DataPoints) > 0 {
			during = g.DataPoints[0].Value
		}
	})
	searchtest.Apply(t, e, videocontract.SubjectUpdated, &videocontract.VideoUpdated{
		VideoId:       id.String(),
		ChangedFields: []videocontract.VideoField{videocontract.VideoField_VIDEO_FIELD_TITLE},
		OccurredAt:    e.At(-time.Minute),
	}, e.Service.OnVideoUpdated)
	e.Video.SetOnGet(nil)
	assert.InDelta(t, 60, during, 1, "the event in flight was a minute old")

	searchtest.Apply(t, e, videocontract.SubjectVisibilityChanged,
		&videocontract.VideoVisibilityChanged{
			VideoId: id.String(), Current: videocontract.Visibility_VISIBILITY_PRIVATE,
			OccurredAt: e.At(time.Second),
		}, e.Service.OnVideoVisibilityChanged)
	_, err := e.Service.Search(t.Context(), models.Query{Text: "metric"}, nil)
	require.NoError(t, err)
	_, err = e.Service.Suggest(t.Context(), "me", 5, nil)
	require.NoError(t, err)

	got := collect(t, reader)
	for _, name := range []string{
		"streamy.search.query.duration",
		"streamy.search.results",
		"streamy.search.hydration.duration",
		"streamy.search.suggest.duration",
		"streamy.search.index.lag",
		"streamy.search.visibility.propagation.lag",
		"streamy.search.index.staleness",
	} {
		assert.Contains(t, got, name)
	}

	g := got["streamy.search.index.staleness"].(metricdata.Gauge[float64])
	require.NotEmpty(t, g.DataPoints)
	assert.Zero(t, g.DataPoints[0].Value, "nothing is in flight now")
}
