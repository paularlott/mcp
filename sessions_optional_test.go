package mcp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Optional sessions (SetSessionsOptional): initialize creates a session, a
// request without one is served anonymously, and a Legacy client that uses
// its session can be asked questions mid-call.

func optionalSessionServer(t *testing.T) (*Server, string) {
	t.Helper()
	s := newElicitServer(t, nil) // JWT sessions, response streaming
	s.SetSessionsOptional(true)
	srv := httptest.NewServer(legacyOnlyHandler(s))
	t.Cleanup(srv.Close)
	return s, srv.URL
}

func postSession(t *testing.T, url, session, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(headerProtocolVersion, "2025-11-25")
	if session != "" {
		req.Header.Set(headerSessionID, session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestSessionsOptional_AnonymousAndExpired(t *testing.T) {
	_, url := optionalSessionServer(t)
	// No session: served, anonymously.
	code, body := postSession(t, url, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	if code != http.StatusOK || !strings.Contains(body, `"ask"`) {
		t.Fatalf("tools/list without a session: %d %s", code, body)
	}
	// An id that is not a session: 404, so the client starts a new one.
	if code, _ := postSession(t, url, "not-a-session", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`); code != http.StatusNotFound {
		t.Fatalf("unknown session: %d", code)
	}
}

func TestSessionsRequiredByDefault(t *testing.T) {
	s := newElicitServer(t, nil)
	srv := httptest.NewServer(legacyOnlyHandler(s))
	defer srv.Close()
	if code, _ := postSession(t, srv.URL, "", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`); code != http.StatusBadRequest {
		t.Fatalf("without a session, sessions required: %d", code)
	}
}

// A Legacy client that keeps its session is asked mid-call.
func TestSessionsOptional_LegacyClientIsAsked(t *testing.T) {
	_, url := optionalSessionServer(t)
	c := NewClient(url, nil, "")
	c.OnElicitation(func(ctx context.Context, req ElicitationRequest) (*ElicitResult, error) {
		return &ElicitResult{Action: ElicitAccept, Content: map[string]any{"name": "Sam"}}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.ProtocolVersion() == MCPProtocolVersionModern {
		t.Fatal("want a Legacy client")
	}
	resp, err := c.CallTool(ctx, "ask", map[string]any{})
	if err != nil || inputText(t, resp) != "accept Sam" {
		t.Fatalf("got %v %v", resp, err)
	}
}

// DELETE drops what the server keeps for the session even when the session
// manager can't revoke the id (JWT); without an id it is refused.
func TestSessionDeleteDropsSessionState(t *testing.T) {
	s, url := optionalSessionServer(t)
	sm := s.getSessionManager()
	id, err := sm.CreateSession(context.Background(), "2025-11-25", false)
	if err != nil {
		t.Fatal(err)
	}
	s.recordHTTPPeer(id, "2025-11-25", elicitCaps)
	s.notifications.subscribeSessionResource(id, "test://x")

	del := func(session string) int {
		req, _ := http.NewRequest(http.MethodDelete, url, nil)
		req.Header.Set(headerProtocolVersion, "2025-11-25")
		if session != "" {
			req.Header.Set(headerSessionID, session)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := del(""); code != http.StatusBadRequest {
		t.Fatalf("DELETE without a session: %d", code)
	}
	code := del(id)
	s.peersMu.Lock()
	_, kept := s.peers[id]
	s.peersMu.Unlock()
	s.notifications.mu.RLock()
	_, subscribed := s.notifications.sessionResources[id]
	s.notifications.mu.RUnlock()
	if kept || subscribed {
		t.Fatalf("DELETE (status %d) left peer %v, subscriptions %v", code, kept, subscribed)
	}
}
