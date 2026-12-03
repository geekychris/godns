package cloudstack

import (
	"errors"
	"strings"
	"sync"
	"time"
)

// errGap means the feed skipped a revision: the caller must resync.
var errGap = errors.New("cloudstack: revision gap, resync required")

// errResync means the server asked for a full resync.
var errResync = errors.New("cloudstack: server requested resync")

// state is the in-memory registry mirror.
type state struct {
	mu        sync.RWMutex
	services  map[string]*svcState
	revision  int64
	lastSync  time.Time // last successful contact with the feed
	synced    bool      // a snapshot has been applied
	connected bool      // a watch stream is currently open
}

type svcState struct {
	svc Service
	rr  wrr
}

func newState() *state { return &state{services: map[string]*svcState{}} }

func key(name string) string { return strings.ToLower(name) }

// replace swaps the whole registry for a snapshot, atomically.
func (s *state) replace(services []Service, rev int64, now time.Time) {
	m := make(map[string]*svcState, len(services))
	for _, svc := range services {
		m[key(svc.Name)] = &svcState{svc: svc}
	}
	s.mu.Lock()
	s.services, s.revision, s.lastSync, s.synced = m, rev, now, true
	s.mu.Unlock()
}

// touch records successful contact with the feed (heartbeat).
func (s *state) touch(now time.Time) {
	s.mu.Lock()
	s.lastSync = now
	s.mu.Unlock()
}

// apply applies one feed event. Revisions must be contiguous.
func (s *state) apply(ev Event, now time.Time) error {
	switch ev.Type {
	case EventResync:
		return errResync
	case EventPing:
		s.touch(now)
		return nil
	case EventSnapshot:
		s.replace(ev.Services, ev.Revision, now)
		return nil
	case EventUpsert, EventDelete:
	default:
		return nil // unknown event types are ignored (forward compatible)
	}

	if ev.Service == nil || ev.Service.Name == "" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.synced || ev.Revision != s.revision+1 {
		if ev.Revision <= s.revision && s.synced {
			s.lastSync = now // duplicate/old event: harmless
			return nil
		}
		return errGap
	}
	if ev.Type == EventUpsert {
		s.services[key(ev.Service.Name)] = &svcState{svc: *ev.Service}
	} else {
		delete(s.services, key(ev.Service.Name))
	}
	s.revision = ev.Revision
	s.lastSync = now
	return nil
}

func (s *state) rev() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision
}

// setConnected records whether a watch stream is open. Disconnecting stamps
// lastSync, so staleness is measured from the moment contact was lost.
func (s *state) setConnected(c bool, now time.Time) {
	s.mu.Lock()
	if c || s.connected { // failed reconnect attempts must not refresh lastSync
		s.lastSync = now
	}
	s.connected = c
	s.mu.Unlock()
}
