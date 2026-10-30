package services

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/playback/models"
)

// MemorySessions is a live store in this process's memory: for tests, and
// for a single process without Valkey. Replicas each holding one would each
// credit their own share of a session, so it is never right for more than
// one.
type MemorySessions struct {
	opts LiveOptions

	mu       sync.Mutex
	sessions map[uuid.UUID]*memoryEntry
	// dirty holds the sessions owed a write, by when they are due.
	dirty map[uuid.UUID]time.Time
}

type memoryEntry struct {
	s       models.LiveSession
	removed bool
}

var _ models.LiveSessions = (*MemorySessions)(nil)

// NewMemorySessions returns an empty memory store.
func NewMemorySessions(opts LiveOptions) *MemorySessions {
	return &MemorySessions{
		opts:     opts,
		sessions: map[uuid.UUID]*memoryEntry{},
		dirty:    map[uuid.UUID]time.Time{},
	}
}

// markDirty makes id due by at, unless it is due sooner; m.mu is held.
func (m *MemorySessions) markDirty(id uuid.UUID, at time.Time) {
	if due, ok := m.dirty[id]; !ok || at.Before(due) {
		m.dirty[id] = micro(at)
	}
}

// Open implements models.LiveSessions.
func (m *MemorySessions) Open(_ context.Context, s models.LiveSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	id := s.Record.ID
	if _, ok := m.sessions[id]; ok {
		return fmt.Errorf("playback: session %s is already open", id)
	}
	m.sessions[id] = &memoryEntry{s: s}
	if s.Dirty {
		m.markDirty(id, s.Last)
	}

	return nil
}

// Seed implements models.LiveSessions.
func (m *MemorySessions) Seed(_ context.Context, s models.LiveSession) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.sessions[s.Record.ID]; ok {
		return false, nil
	}
	m.sessions[s.Record.ID] = &memoryEntry{s: s}

	return true, nil
}

// get returns a session that can still change; m.mu is held.
func (m *MemorySessions) get(id uuid.UUID) (*memoryEntry, error) {
	e, ok := m.sessions[id]
	switch {
	case !ok:
		return nil, models.ErrNotLive
	case e.removed:
		return nil, models.ErrNotFound
	case e.s.Record.EndedAt != nil:
		return nil, models.ErrEnded
	}

	return e, nil
}

// Heartbeat implements models.LiveSessions.
func (m *MemorySessions) Heartbeat(
	_ context.Context,
	id uuid.UUID,
	b models.Beat,
) (models.BeatResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	e, err := m.get(id)
	if err != nil {
		return models.BeatResult{}, err
	}
	res := applyBeat(&e.s, b, m.opts.CreditCap)
	m.markDirty(id, b.Now)

	return res, nil
}

// End implements models.LiveSessions.
func (m *MemorySessions) End(_ context.Context, id uuid.UUID, now time.Time) (models.Claim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	e, err := m.get(id)
	if err != nil {
		return models.Claim{}, err
	}
	endSession(&e.s, now)
	delete(m.dirty, id)
	c, _, _ := claimSession(&e.s, now, m.opts.ResumeInterval)

	return c, nil
}

// Claim implements models.LiveSessions.
func (m *MemorySessions) Claim(
	_ context.Context,
	now time.Time,
	limit int,
) ([]models.Claim, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	type due struct {
		id uuid.UUID
		at time.Time
	}
	var ready []due
	for id, at := range m.dirty {
		if us(at) <= us(now) {
			ready = append(ready, due{id, at})
		}
	}
	slices.SortFunc(ready, func(a, b due) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.id.String(), b.id.String()))
	})

	var out []models.Claim
	for _, d := range ready[:min(limit, len(ready))] {
		delete(m.dirty, d.id)
		e, ok := m.sessions[d.id]
		if !ok || e.removed {
			continue
		}
		c, owed, requeue := claimSession(&e.s, now, m.opts.ResumeInterval)
		if !requeue.IsZero() {
			m.dirty[d.id] = requeue
		}
		if owed {
			out = append(out, c)
		}
	}

	return out, nil
}

// Restore implements models.LiveSessions.
func (m *MemorySessions) Restore(_ context.Context, claims []models.Claim, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, c := range claims {
		id := c.State.Record.ID
		e, ok := m.sessions[id]
		if !ok || e.removed {
			continue
		}
		e.s.Dirty = e.s.Dirty || c.Session
		e.s.ViewPending = e.s.ViewPending || c.View
		if c.Resume {
			e.s.ResumeDirty, e.s.ResumeAt = true, time.Time{}
		}
		m.markDirty(id, now)
	}

	return nil
}

// Sweep implements models.LiveSessions. It also drops ended and forgotten
// sessions whose state has outlived the TTL, as Valkey expires them.
func (m *MemorySessions) Sweep(
	_ context.Context, now, cutoff time.Time, limit int,
) ([]models.SessionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var silent []*memoryEntry
	for id, e := range m.sessions {
		switch {
		case e.removed || e.s.Record.EndedAt != nil:
			if now.Sub(lastTouched(e.s)) > m.opts.TTL {
				delete(m.sessions, id)
				delete(m.dirty, id)
			}
		case us(e.s.Last) < us(cutoff):
			silent = append(silent, e)
		}
	}
	slices.SortFunc(silent, func(a, b *memoryEntry) int {
		return cmp.Or(a.s.Last.Compare(b.s.Last),
			cmp.Compare(a.s.Record.ID.String(), b.s.Record.ID.String()))
	})

	var out []models.SessionRecord
	for _, e := range silent[:min(limit, len(silent))] {
		endSession(&e.s, now)
		m.markDirty(e.s.Record.ID, now)
		out = append(out, e.s.Record)
	}

	return out, nil
}

// lastTouched is when an ended or forgotten session last changed.
func lastTouched(s models.LiveSession) time.Time {
	if s.Record.EndedAt != nil && s.Record.EndedAt.After(s.Last) {
		return *s.Record.EndedAt
	}

	return s.Last
}

// EndVideo implements models.LiveSessions.
func (m *MemorySessions) EndVideo(
	_ context.Context, videoID uuid.UUID, now time.Time,
) ([]models.SessionRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []models.SessionRecord
	for id, e := range m.sessions {
		if e.removed || e.s.Record.EndedAt != nil || e.s.Record.VideoID != videoID {
			continue
		}
		endSession(&e.s, now)
		m.markDirty(id, now)
		out = append(out, e.s.Record)
	}

	return out, nil
}

// ForgetVideo implements models.LiveSessions.
func (m *MemorySessions) ForgetVideo(_ context.Context, videoID uuid.UUID) (int, error) {
	return m.forget(func(r models.SessionRecord) bool { return r.VideoID == videoID }), nil
}

// ForgetViewer implements models.LiveSessions.
func (m *MemorySessions) ForgetViewer(_ context.Context, viewerID uuid.UUID) (int, error) {
	return m.forget(func(r models.SessionRecord) bool {
		return r.ViewerID != nil && *r.ViewerID == viewerID
	}), nil
}

func (m *MemorySessions) forget(match func(models.SessionRecord) bool) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	open := 0
	for id, e := range m.sessions {
		if e.removed || !match(e.s.Record) {
			continue
		}
		if e.s.Record.EndedAt == nil {
			open++
		}
		e.removed = true
		delete(m.dirty, id)
	}

	return open
}
