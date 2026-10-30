package resilience

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var unavailable = status.Error(codes.Unavailable, "down")

func fast(opts Options) Options {
	opts.BaseBackoff = time.Millisecond
	opts.MaxBackoff = time.Millisecond
	return opts
}

func counting(calls *atomic.Int32, errs ...error) func(context.Context) (int, error) {
	return func(context.Context) (int, error) {
		n := int(calls.Add(1))
		if n <= len(errs) {
			return 0, errs[n-1]
		}
		return n, nil
	}
}

func TestReadRetriesTransientFailures(t *testing.T) {
	p := New("users", fast(Options{Retries: 2}))
	var calls atomic.Int32

	got, err := Read(t.Context(), p, "GetChannels", counting(&calls, unavailable, unavailable))
	require.NoError(t, err)
	assert.Equal(t, 3, got)
	assert.Equal(t, int32(3), calls.Load())
}

func TestReadGivesUpAfterRetries(t *testing.T) {
	p := New("users", fast(Options{Retries: 1, FailureThreshold: 100}))
	var calls atomic.Int32

	_, err := Read(
		t.Context(),
		p,
		"GetChannels",
		counting(&calls, unavailable, unavailable, unavailable),
	)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, int32(2), calls.Load())
}

func TestWritesAreNeverRetried(t *testing.T) {
	p := New("recommendations", fast(Options{Retries: 5}))
	var calls atomic.Int32

	_, err := Write(t.Context(), p, "SetSuppression", counting(&calls, unavailable))
	assert.Error(t, err)
	assert.Equal(t, int32(1), calls.Load())
}

func TestPermanentErrorsAreNotRetriedAndDoNotTrip(t *testing.T) {
	p := New("video", fast(Options{Retries: 3, FailureThreshold: 1}))
	var calls atomic.Int32

	for range 3 {
		_, err := Read(t.Context(), p, "GetVideos", func(context.Context) (int, error) {
			calls.Add(1)
			return 0, status.Error(codes.NotFound, "no such video")
		})
		assert.Equal(t, codes.NotFound, status.Code(err))
	}
	assert.Equal(t, int32(3), calls.Load(), "one call each, no retries")

	_, err := Read(
		t.Context(),
		p,
		"GetVideos",
		func(context.Context) (int, error) { return 1, nil },
	)
	assert.NoError(t, err, "the breaker stayed closed")
}

func TestBreakerOpensProbesAndCloses(t *testing.T) {
	p := New(
		"engagement",
		fast(Options{Retries: NoRetries, FailureThreshold: 2, Cooldown: time.Minute}),
	)
	now := time.Now()
	p.now = func() time.Time { return now }

	fail := func(context.Context) (int, error) { return 0, unavailable }
	_, _ = Read(t.Context(), p, "op", fail)
	_, _ = Read(t.Context(), p, "op", fail)

	var calls atomic.Int32
	_, err := Read(t.Context(), p, "op", counting(&calls))
	assert.ErrorIs(t, err, ErrOpen)
	assert.Zero(t, calls.Load(), "an open breaker does not call the port")

	// After the cooldown one probe is let through; a failure reopens.
	now = now.Add(time.Minute)
	_, err = Read(t.Context(), p, "op", fail)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	_, err = Read(t.Context(), p, "op", counting(&calls))
	assert.ErrorIs(t, err, ErrOpen)

	// A successful probe closes it.
	now = now.Add(time.Minute)
	_, err = Read(t.Context(), p, "op", counting(&calls))
	require.NoError(t, err)
	_, err = Read(t.Context(), p, "op", counting(&calls))
	require.NoError(t, err)
}

func TestHalfOpenAdmitsOneProbe(t *testing.T) {
	p := New(
		"x",
		fast(Options{Retries: NoRetries, FailureThreshold: 1, Cooldown: time.Millisecond}),
	)
	_, _ = Read(t.Context(), p, "op", func(context.Context) (int, error) { return 0, unavailable })
	time.Sleep(2 * time.Millisecond)

	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_, _ = Read(context.Background(), p, "op", func(context.Context) (int, error) {
			close(started)
			<-release
			return 1, nil
		})
	}()
	<-started

	_, err := Read(t.Context(), p, "op", func(context.Context) (int, error) { return 1, nil })
	assert.ErrorIs(t, err, ErrOpen, "only one probe while half-open")
	close(release)
}

func TestTimeoutAppliesPerAttempt(t *testing.T) {
	p := New("x", fast(Options{Timeout: 10 * time.Millisecond, Retries: NoRetries}))

	_, err := Read(t.Context(), p, "op", func(ctx context.Context) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	})
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestCancelledCallerStopsRetrying(t *testing.T) {
	p := New(
		"x",
		Options{Retries: 10, BaseBackoff: time.Hour, MaxBackoff: time.Hour, FailureThreshold: 100},
	)
	ctx, cancel := context.WithCancel(t.Context())

	var calls atomic.Int32
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	_, err := Read(ctx, p, "op", counting(&calls, unavailable, unavailable))
	assert.Error(t, err)
	assert.Equal(t, int32(1), calls.Load())
}

func TestIsTransient(t *testing.T) {
	assert.False(t, isTransient(nil))
	assert.True(t, isTransient(context.DeadlineExceeded))
	assert.True(t, isTransient(errors.New("plain errors are unknown")))
	assert.True(t, isTransient(status.Error(codes.Internal, "")))
	assert.False(t, isTransient(status.Error(codes.InvalidArgument, "")))
	assert.False(t, isTransient(status.Error(codes.PermissionDenied, "")))
}

func TestDefaults(t *testing.T) {
	o := Options{}.withDefaults()
	assert.Equal(t, 2, o.Retries)
	assert.Equal(t, 0, Options{Retries: NoRetries}.withDefaults().Retries)
	assert.Positive(t, o.Timeout)
	assert.Positive(t, o.Cooldown)
}
