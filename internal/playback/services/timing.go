package services

import (
	"context"
	"sync/atomic"
	"time"
)

// LiveTiming adds up the time one request spent waiting on the live session
// store. With the Valkey store that is a network round trip per operation,
// paid identically in the monolith and the micro-services builds, so a
// comparison of the two reports it apart from the rest of the request rather
// than letting it blur the difference the architecture makes. The API writes
// it as the request's Server-Timing.
type LiveTiming struct {
	store atomic.Pointer[string]
	total atomic.Int64
	calls atomic.Int64
}

type liveTimingKey struct{}

// WithLiveTiming returns a context whose live store operations are added to
// the returned LiveTiming.
func WithLiveTiming(ctx context.Context) (context.Context, *LiveTiming) {
	t := &LiveTiming{}

	return context.WithValue(ctx, liveTimingKey{}, t), t
}

func (t *LiveTiming) add(store string, d time.Duration) {
	t.store.Store(&store)
	t.total.Add(int64(d))
	t.calls.Add(1)
}

// Total is the time spent in the store, and how many operations it took.
func (t *LiveTiming) Total() (time.Duration, int) {
	return time.Duration(t.total.Load()), int(t.calls.Load())
}

// Store names the store the operations went to, or "" if there were none.
func (t *LiveTiming) Store() string {
	if s := t.store.Load(); s != nil {
		return *s
	}

	return ""
}

// recordLiveTiming adds d to the request's LiveTiming, if it has one.
func recordLiveTiming(ctx context.Context, store string, d time.Duration) {
	if t, ok := ctx.Value(liveTimingKey{}).(*LiveTiming); ok {
		t.add(store, d)
	}
}
