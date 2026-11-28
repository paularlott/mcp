package mcp

import (
	"testing"
	"time"
)

func janitorArmed(s *Server) bool {
	s.janitorMu.Lock()
	defer s.janitorMu.Unlock()
	return s.janitor != nil
}

// An idle session's peer and resource subscriptions are swept even when no
// new session arrives, and the janitor stops once nothing is left.
func TestJanitor_SweepsIdleSessions(t *testing.T) {
	s := NewServer("x", "1")
	defer s.Shutdown()
	if janitorArmed(s) {
		t.Fatal("armed with nothing to sweep")
	}

	s.recordHTTPPeer("s1", MCPProtocolVersionLatest, elicitCaps)
	s.recordHTTPPeer("s2", MCPProtocolVersionLatest, elicitCaps)
	s.notifications.subscribeSessionResource("s1", "test://a")
	if !janitorArmed(s) {
		t.Fatal("not armed with a peer to sweep")
	}

	// s1 has gone quiet; s2 is still waiting for an answer.
	old := time.Now().Add(-3 * time.Hour)
	s.peers["s1"].seen = old
	s.peers["s2"].seen = old
	s.peers["s2"].await("id", "")
	s.notifications.sessionResources["s1"].lastSeen = old

	s.sweepIdleSessions()
	if _, ok := s.peers["s1"]; ok {
		t.Fatal("idle peer kept")
	}
	if _, ok := s.peers["s2"]; !ok {
		t.Fatal("peer awaiting an answer swept")
	}
	if len(s.notifications.sessionResources) != 0 {
		t.Fatal("idle subscriptions kept")
	}
	if !janitorArmed(s) {
		t.Fatal("not re-armed while a peer is left")
	}

	s.peers["s2"].forget("id")
	s.sweepIdleSessions()
	if len(s.peers) != 0 || janitorArmed(s) {
		t.Fatalf("peers %v, armed %v: want none and stopped", s.peers, janitorArmed(s))
	}
}

// The timer itself runs the sweep.
func TestJanitor_RunsOnItsOwn(t *testing.T) {
	saved := janitorInterval
	janitorInterval = 10 * time.Millisecond
	defer func() { janitorInterval = saved }()

	s := NewServer("x", "1")
	defer s.Shutdown()
	s.recordHTTPPeer("s1", MCPProtocolVersionLatest, elicitCaps)
	s.peersMu.Lock()
	s.peers["s1"].seen = time.Now().Add(-3 * time.Hour)
	s.peersMu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		s.peersMu.Lock()
		n := len(s.peers)
		s.peersMu.Unlock()
		if n == 0 && !janitorArmed(s) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("peers left %d, armed %v", n, janitorArmed(s))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestJanitor_StopsOnShutdown(t *testing.T) {
	s := NewServer("x", "1")
	s.recordHTTPPeer("s1", MCPProtocolVersionLatest, elicitCaps)
	s.Shutdown()
	if janitorArmed(s) {
		t.Fatal("still armed after Shutdown")
	}
	s.recordHTTPPeer("s2", MCPProtocolVersionLatest, elicitCaps)
	if janitorArmed(s) {
		t.Fatal("armed after Shutdown")
	}
}
