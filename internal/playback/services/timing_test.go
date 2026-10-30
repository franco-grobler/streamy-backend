package services

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/playback/models"
)

func TestInstrumentAddsUpALiveTiming(t *testing.T) {
	live := Instrument(NewMemorySessions(LiveOptions{TTL: time.Minute}), "memory", NewMetrics())

	ctx, timing := WithLiveTiming(context.Background())
	_, err := live.Heartbeat(ctx, uuid.NewV7(), models.Beat{Now: time.Now()})
	require.ErrorIs(t, err, models.ErrNotLive)
	_, err = live.Claim(ctx, time.Now(), 10)
	require.NoError(t, err)

	total, calls := timing.Total()
	assert.Equal(t, 2, calls, "refusals are waited for too")
	assert.Positive(t, total)
	assert.Equal(t, "memory", timing.Store())

	_, err = live.Claim(context.Background(), time.Now(), 10)
	require.NoError(t, err)
	_, calls = timing.Total()
	assert.Equal(t, 2, calls, "only the request's own context counts")
}
