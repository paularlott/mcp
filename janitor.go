package mcp

import "time"

// The janitor drops per-session state left behind by Legacy HTTP sessions
// that went away without a DELETE: the elicitation peers (elicitation.go)
// and resource subscriptions (resource_subscriptions.go). Each is swept once
// idle for its own limit; the janitor makes sure that happens even when no
// new session arrives to trigger a sweep. It runs only while there is state
// to sweep, so an idle server holds no timer, and Shutdown stops it.

// janitorInterval is how often the janitor sweeps while there is state (a
// var for tests).
var janitorInterval = time.Minute

// armJanitor schedules a sweep unless one is already scheduled. After
// Shutdown no timer is kept; a Legacy HTTP session still served then is
// swept in line instead, at most once per janitorInterval. Callers must not
// hold peersMu or the notification hub's lock.
func (s *Server) armJanitor() {
	s.janitorMu.Lock()
	if s.isShutdown() {
		due := time.Since(s.janitorLastSweep) >= janitorInterval
		if due {
			s.janitorLastSweep = time.Now()
		}
		s.janitorMu.Unlock()
		if due {
			s.sweepNow()
		}
		return
	}
	defer s.janitorMu.Unlock()
	if s.janitor != nil {
		return
	}
	s.janitor = time.AfterFunc(janitorInterval, s.sweepIdleSessions)
}

// sweepIdleSessions is the timer's sweep: it drops idle sessions' state and
// re-arms while any is left. The timer is cleared before sweeping, so state
// recorded during the sweep arms a new one rather than finding this one.
func (s *Server) sweepIdleSessions() {
	s.janitorMu.Lock()
	s.janitor = nil
	s.janitorMu.Unlock()
	if s.sweepNow() > 0 {
		s.armJanitor()
	}
}

// sweepNow drops idle sessions' state and reports how much is left.
func (s *Server) sweepNow() int {
	now := time.Now()
	return s.sweepHTTPPeers(now) + s.notifications.sweepSessionResources(now)
}

// stopJanitor cancels a scheduled sweep (Shutdown).
func (s *Server) stopJanitor() {
	s.janitorMu.Lock()
	defer s.janitorMu.Unlock()
	if s.janitor != nil {
		s.janitor.Stop()
		s.janitor = nil
	}
}

func (s *Server) isShutdown() bool {
	select {
	case <-s.shutdownCh:
		return true
	default:
		return false
	}
}
