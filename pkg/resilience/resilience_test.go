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

// A caller that gives up says nothing about the provider. Its abandoned
// calls must not open the breaker on every other caller, whichever error the
// provider's side reports for them: Internal in process, Canceled over gRPC.
func TestCallsTheCallerAbandonedDoNotTripTheBreaker(t *testing.T) {
	p := New("users", Options{FailureThreshold: 2, Retries: NoRetries})

	for range 5 {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, _ = Read(ctx, p, "GetChannels", func(context.Context) (int, error) {
			return 0, status.Error(codes.Internal, "store: context canceled")
		})
	}

	_, err := Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 1, nil
	})
	assert.NoError(t, err, "the breaker is still closed")
}

// An abandoned probe leaves the breaker half-open for the next caller to
// probe, rather than closed on no evidence or stuck refusing everyone.
func TestAnAbandonedProbeLetsTheNextCallerProbe(t *testing.T) {
	p := New("users", Options{FailureThreshold: 1, Retries: NoRetries, Cooldown: time.Millisecond})
	_, _ = Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 0, unavailable
	})
	time.Sleep(5 * time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _ = Read(ctx, p, "GetChannels", func(context.Context) (int, error) {
		return 0, status.Error(codes.Canceled, "context canceled")
	})

	var probed atomic.Bool
	_, err := Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		probed.Store(true)
		return 1, nil
	})
	require.NoError(t, err)
	assert.True(t, probed.Load(), "the next caller was let through to probe")
}

// A hung provider usually shows up as the caller's own deadline expiring
// first: feed gives hydration 500ms and search gives ranking 80ms, both under
// the policy's 2s. Those calls must still count against the provider, or its
// breaker never opens and every request keeps waiting out its deadline.
func TestACallersExpiredDeadlineCountsAgainstTheProvider(t *testing.T) {
	p := New("users", Options{FailureThreshold: 3, Retries: NoRetries})
	var calls atomic.Int32

	for range 20 {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		_, _ = Read(ctx, p, "GetChannels", func(ctx context.Context) (int, error) {
			calls.Add(1)
			<-ctx.Done()
			return 0, ctx.Err()
		})
		cancel()
	}

	assert.Equal(t, int32(3), calls.Load(), "the breaker opened after the threshold")
	_, err := Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 1, nil
	})
	assert.ErrorIs(t, err, ErrOpen)
}

// A call admitted before the breaker opened, abandoned while another caller
// holds the half-open probe, must leave that probe the only one in flight.
func TestAnAbandonedCallReleasesOnlyItsOwnProbe(t *testing.T) {
	p := New("users", Options{FailureThreshold: 1, Retries: NoRetries, Cooldown: time.Millisecond})

	// A call in flight while the breaker is still closed.
	early, cancelEarly := context.WithCancel(t.Context())
	earlyStarted, earlyDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(earlyDone)
		_, _ = Read(early, p, "GetChannels", func(ctx context.Context) (int, error) {
			close(earlyStarted)
			<-ctx.Done()
			return 0, status.Error(codes.Canceled, "context canceled")
		})
	}()
	<-earlyStarted

	// The breaker opens, cools down, and a probe goes out and hangs.
	_, _ = Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 0, unavailable
	})
	time.Sleep(5 * time.Millisecond)
	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		_, _ = Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
			close(probeStarted)
			<-releaseProbe
			return 1, nil
		})
	}()
	<-probeStarted

	// The early caller gives up. Its call was never the probe.
	cancelEarly()
	<-earlyDone

	_, err := Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 1, nil
	})
	assert.ErrorIs(t, err, ErrOpen, "the probe in flight is still the only one")

	close(releaseProbe)
	<-probeDone
}

// An answer that arrives after the caller's deadline counts as none, in
// process as it does over gRPC, where the deadline ends the call: the
// caller gets DeadlineExceeded and the provider is charged a failure. Search
// gives ranking 80ms and the in-process ranker never fails, so otherwise a
// slow ranker trips its breaker in one build and not the other.
func TestALateAnswerCountsAsNone(t *testing.T) {
	p := New("recommendations", Options{FailureThreshold: 3, Retries: NoRetries})
	var calls atomic.Int32

	for range 5 {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		got, err := Read(ctx, p, "RankSuggestions", func(context.Context) (int, error) {
			calls.Add(1)
			time.Sleep(40 * time.Millisecond) // ignores ctx, as an in-process call may
			return 1, nil
		})
		cancel()
		if !errors.Is(err, ErrOpen) {
			assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
			assert.Zero(t, got, "the late answer is not handed on")
		}
	}

	assert.Equal(t, int32(3), calls.Load(), "the breaker opened after the threshold")
}

// A caller whose time is already spent does not call the provider, and
// does not charge it a failure it had no part in: over gRPC such a call
// never leaves the client.
func TestACallerWithNoTimeLeftNeitherCallsNorBlamesTheProvider(t *testing.T) {
	p := New("users", Options{FailureThreshold: 1, Retries: NoRetries})
	var calls atomic.Int32

	for range 5 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
		<-ctx.Done()
		_, err := Read(ctx, p, "GetViewerPreferences", counting(&calls))
		cancel()
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	}

	assert.Zero(t, calls.Load())
	_, err := Read(t.Context(), p, "GetViewerPreferences", counting(&calls))
	assert.NoError(t, err, "the breaker is still closed")
}

// Over gRPC the provider's side sees its caller's deadline end either as its
// own deadline or as the caller cancelling, whichever reaches it first. A
// cancellation at the deadline is the deadline, so a nested call counts it
// whichever way it arrived, as the monolith always does.
func TestACancellationAtTheDeadlineCountsAsTheDeadline(t *testing.T) {
	p := New("users", Options{FailureThreshold: 3, Retries: NoRetries})
	var calls atomic.Int32

	for range 5 {
		deadline := time.Now().Add(30 * time.Millisecond)
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		stop := time.AfterFunc(time.Until(deadline)-2*time.Millisecond, cancel)
		_, _ = Read(ctx, p, "GetViewerPreferences", func(ctx context.Context) (int, error) {
			calls.Add(1)
			<-ctx.Done()
			return 0, status.Error(codes.Canceled, "context canceled")
		})
		stop.Stop()
		cancel()
	}

	assert.Equal(t, int32(3), calls.Load(), "the breaker opened after the threshold")
}

// A Canceled status from the provider's side while the caller is still
// waiting is no answer about the provider's health either way: it must not
// close a half-open breaker as a success would.
func TestACanceledAnswerDoesNotCloseAHalfOpenBreaker(t *testing.T) {
	p := New("users", Options{FailureThreshold: 1, Retries: NoRetries, Cooldown: time.Millisecond})
	_, _ = Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 0, unavailable
	})
	time.Sleep(5 * time.Millisecond)

	_, err := Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 0, status.Error(codes.Canceled, "grpc: the client connection is closing")
	})

	assert.Equal(t, codes.Canceled, status.Code(err))
	p.mu.Lock()
	defer p.mu.Unlock()
	assert.Equal(t, halfOpen, p.state, "still half-open, for the next caller to probe")
	assert.False(t, p.probing)
}

// Only the probe decides a breaker that is not closed. A call admitted
// before the breaker opened that then succeeds says nothing about the
// provider since, and must not close it ahead of its cooldown.
func TestALateSuccessDoesNotCloseAnOpenBreaker(t *testing.T) {
	p := New("users", Options{FailureThreshold: 1, Retries: NoRetries, Cooldown: time.Hour})

	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
			close(started)
			<-release
			return 1, nil
		})
	}()
	<-started

	_, _ = Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 0, unavailable
	})
	close(release)
	<-done

	_, err := Read(t.Context(), p, "GetChannels", func(context.Context) (int, error) {
		return 1, nil
	})
	assert.ErrorIs(t, err, ErrOpen, "still open, until its cooldown")
}
