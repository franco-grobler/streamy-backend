package hashers

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowHasher records how many calls overlap.
type slowHasher struct {
	running, peak atomic.Int32
}

func (s *slowHasher) enter() func() {
	n := s.running.Add(1)
	for {
		p := s.peak.Load()
		if n <= p || s.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(10 * time.Millisecond)
	return func() { s.running.Add(-1) }
}

func (s *slowHasher) CreateHash(raw string) (string, error) {
	defer s.enter()()
	return "$fake$" + raw, nil
}

func (s *slowHasher) CompareHashAndPassword(hash, raw string) bool {
	defer s.enter()()
	return hash == "$fake$"+raw
}

func TestLimitBoundsConcurrentWork(t *testing.T) {
	inner := &slowHasher{}
	h := Limit(inner, 3)

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if i%2 == 0 {
				_, err := h.CreateHash("pw")
				assert.NoError(t, err)
			} else {
				assert.True(t, h.CompareHashAndPassword("$fake$pw", "pw"))
			}
		})
	}
	wg.Wait()

	assert.Equal(t, int32(3), inner.peak.Load(), "hashes and comparisons share the bound")
	assert.Zero(t, inner.running.Load())
}

func TestLimitPassesResultsThrough(t *testing.T) {
	h := Limit(NewArgon2ID(8, 1, 1, 8, 16), 1)

	hash, err := h.CreateHash("a long enough password")
	require.NoError(t, err)
	assert.True(t, h.CompareHashAndPassword(hash, "a long enough password"))
	assert.False(t, h.CompareHashAndPassword(hash, "another password"))
}

func TestLimitWithoutBoundIsIdentity(t *testing.T) {
	inner := &slowHasher{}
	assert.Same(t, Hasher(inner), Limit(inner, 0))
	assert.Same(t, Hasher(inner), Limit(inner, -1))
}
