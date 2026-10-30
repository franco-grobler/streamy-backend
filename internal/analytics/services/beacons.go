package services

import (
	"context"
	"sync"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/analytics/models"
)

// SubjectBeacons labels beacon rows in the ingest metrics, beside the bus
// subjects the other rows arrive on.
const SubjectBeacons = "analytics.beacons"

// limiter allows each client a number of beacons per minute, in fixed
// windows. It is per instance: a client spread across replicas gets the
// limit on each, which is enough to stop a runaway client without
// coordinating replicas.
type limiter struct {
	mu        sync.Mutex
	perMinute int
	now       func() time.Time
	window    time.Time
	used      map[string]int
}

func newLimiter(perMinute int, now func() time.Time) *limiter {
	return &limiter{perMinute: perMinute, now: now, used: map[string]int{}}
}

// take reports whether the client may report n more beacons, and counts
// them if so.
func (l *limiter) take(client string, n int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if window := l.now().Truncate(time.Minute); !window.Equal(l.window) {
		l.window, l.used = window, map[string]int{}
	}
	if l.used[client]+n > l.perMinute {
		return false
	}
	l.used[client] += n

	return true
}

// RecordBeacons validates a client's beacons and hands those it accepts to
// the ingest buffer without waiting for them to be written. A beacon is
// rejected when it names no video, or claims a time too far from now to be
// believed. client keys the rate limit: the beacons' client identifier, the
// signed-in caller, or the remote address, in that order of preference.
func (s *Service) RecordBeacons(
	_ context.Context,
	caller *uuid.UUID,
	client string,
	beacons []models.Beacon,
) (accepted, rejected int, err error) {
	if !s.limiter.take(client, len(beacons)) {
		return 0, 0, models.ErrRateLimited
	}

	now := s.clock()
	rows := make([]models.Row, 0, len(beacons))
	for _, b := range beacons {
		if b.VideoID == nil ||
			b.OccurredAt.Before(now.Add(-s.config.Beacons.MaxSkew)) ||
			b.OccurredAt.After(now.Add(s.config.Beacons.MaxSkew)) {
			rejected++
			continue
		}
		rows = append(rows, models.Row{
			EventID:    uuid.NewV7(),
			Kind:       b.Kind,
			OccurredAt: b.OccurredAt.UTC().Truncate(time.Microsecond),
			VideoID:    b.VideoID,
			ChannelID:  b.ChannelID,
			UserID:     caller,
			ClientID:   b.ClientID,
			Label:      b.Surface,
		})
	}

	if len(rows) > 0 && !s.Offer(SubjectBeacons, rows) {
		return 0, 0, models.ErrRateLimited
	}

	return len(rows), rejected, nil
}
