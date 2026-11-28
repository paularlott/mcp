package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Fixes from the review of the elicitation additions (janitor, in-process
// input, the application handler).

// The sweep clears its timer before it sweeps, so state recorded while it
// runs arms a new timer rather than finding the old one, which the sweep then
// drops without re-arming when it counted nothing left. The test holds the
// peers lock to stop the sweep part way through and checks the timer is
// already gone; then a peer recorded mid-sweep must leave a timer armed.
func TestJanitor_RecordDuringSweepKeepsJanitor(t *testing.T) {
	s := NewServer("x", "1")
	defer s.Shutdown()
	s.janitorMu.Lock()
	s.janitor = time.AfterFunc(time.Hour, func() {}) // the timer now firing
	s.janitorMu.Unlock()

	s.peersMu.Lock()
	done := make(chan struct{})
	go func() { s.sweepIdleSessions(); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for janitorArmed(s) {
		if time.Now().After(deadline) {
			s.peersMu.Unlock()
			t.Fatal("the sweep still holds its timer while sweeping")
		}
		time.Sleep(time.Millisecond)
	}
	// Mid-sweep: record a peer (as recordHTTPPeer does, without its lock).
	s.peers = map[string]*clientPeer{"s1": {seen: time.Now()}}
	s.peersMu.Unlock()
	s.armJanitor()
	<-done
	if !janitorArmed(s) {
		t.Fatal("peer recorded during the sweep, janitor not armed")
	}
}

// A live session keeps its peer however long it goes without a tool call: any
// request refreshes it, and a session with a GET stream open is never swept.
func TestJanitor_LiveSessionsKeepTheirPeers(t *testing.T) {
	s := NewServer("x", "1")
	defer s.Shutdown()
	s.recordHTTPPeer("quiet", MCPProtocolVersionLatest, elicitCaps)
	s.recordHTTPPeer("streaming", MCPProtocolVersionLatest, elicitCaps)
	s.recordHTTPPeer("gone", MCPProtocolVersionLatest, elicitCaps)
	old := time.Now().Add(-3 * time.Hour)
	for _, k := range []string{"quiet", "streaming", "gone"} {
		s.peers[k].seen = old
	}
	s.touchHTTPPeer("quiet") // what checkSession does for every request
	id := s.notifications.subscribeForSession("streaming", nopSink{})
	defer s.notifications.unsubscribe(id)

	s.sweepNow()
	if _, ok := s.peers["quiet"]; !ok {
		t.Fatal("a session that just made a request lost its peer")
	}
	if _, ok := s.peers["streaming"]; !ok {
		t.Fatal("a session with a GET stream open lost its peer")
	}
	if _, ok := s.peers["gone"]; ok {
		t.Fatal("an idle session kept its peer")
	}
}

type nopSink struct{}

func (nopSink) send(string, any) {}

// After Shutdown no timer runs, but a server still serving Legacy HTTP keeps
// sweeping, in line.
func TestJanitor_SweepsAfterShutdown(t *testing.T) {
	s := NewServer("x", "1")
	s.recordHTTPPeer("s1", MCPProtocolVersionLatest, elicitCaps)
	s.Shutdown()
	s.peersMu.Lock()
	s.peers["s1"].seen = time.Now().Add(-3 * time.Hour)
	s.peersMu.Unlock()
	s.recordHTTPPeer("s2", MCPProtocolVersionLatest, elicitCaps)
	if janitorArmed(s) {
		t.Fatal("timer armed after Shutdown")
	}
	s.peersMu.Lock()
	defer s.peersMu.Unlock()
	if _, ok := s.peers["s1"]; ok {
		t.Fatal("idle peer kept after Shutdown")
	}
	if _, ok := s.peers["s2"]; !ok {
		t.Fatal("new peer dropped")
	}
}

// In-process State is not accepted for an MCP client's tools/call, nor the
// reverse, and it is bound to the principal WithInputPrincipal names.
func TestCallToolWithInput_StateIsInProcessAndPerUser(t *testing.T) {
	s := inprocessServer(t, &atomic.Int32{})
	alice := WithInputPrincipal(context.Background(), "alice")
	_, need, err := s.CallToolWithInput(alice, "ask", nil, nil)
	if err != nil || need == nil {
		t.Fatal(need, err)
	}
	answer := map[string]*ElicitResult{"name": acceptName("A")}

	bob := WithInputPrincipal(context.Background(), "bob")
	if _, _, err := s.CallToolWithInput(bob, "ask", nil, &ToolInput{Responses: answer, State: need.State}); !errors.Is(err, ErrInvalidElicitationResult) {
		t.Fatalf("another user's State: %v", err)
	}
	if _, _, err := s.CallToolWithInput(context.Background(), "ask", nil, &ToolInput{Responses: answer, State: need.State}); !errors.Is(err, ErrInvalidElicitationResult) {
		t.Fatalf("State used with no user: %v", err)
	}
	if resp, _, err := s.CallToolWithInput(alice, "ask", nil, &ToolInput{Responses: answer, State: need.State}); err != nil || inputText(t, resp) != "accept A" {
		t.Fatalf("the user's own State: %v %v", resp, err)
	}

	// The same State over the wire, for the same tool and arguments.
	m, perr := s.newMRTR(context.Background(), "tools/call", mustRaw(map[string]any{
		"name": "ask", "arguments": map[string]any{}, "requestState": need.State,
		"inputResponses": map[string]any{"name": map[string]any{"action": "accept", "content": map[string]any{"name": "A"}}},
	}))
	if perr == nil || m != nil || !strings.Contains(perr.Data.(map[string]any)["details"].(string), "different request") {
		t.Fatalf("in-process State accepted on the wire: %v", perr)
	}

	// And a wire State is not taken in-process.
	srv := newInprocessHTTP(t, s)
	_, wireState := inputRequired(t, modernElicitCall(t, srv, "tools/call", map[string]any{"name": "ask", "arguments": map[string]any{}}, elicitCaps))
	if _, _, err := s.CallToolWithInput(context.Background(), "ask", nil, &ToolInput{Responses: answer, State: wireState}); !errors.Is(err, ErrInvalidElicitationResult) {
		t.Fatalf("wire State accepted in-process: %v", err)
	}
}

func mustRaw(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

func newInprocessHTTP(t *testing.T, s *Server) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(s.HandleRequest))
	t.Cleanup(srv.Close)
	return srv.URL
}

// CallToolWithInput fills defaults as the handler path does, and leaves the
// caller's client capabilities and info in ctx alone.
func TestCallToolWithInput_DefaultsAndContext(t *testing.T) {
	s := NewServer("x", "1")
	var seenCaps map[string]any
	s.RegisterTool(NewTool("colour", "asks for a colour"), func(ctx context.Context, req *ToolRequest) (*ToolResponse, error) {
		seenCaps = ClientCapabilitiesFromContext(ctx)
		res, err := Elicit(ctx, ElicitForm{Key: "c", Message: "Colour?", Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"color": map[string]any{"type": "string", "default": "blue"}},
			"required":   []string{"color"},
		}})
		if err != nil {
			return nil, err
		}
		return NewToolResponseText(res.Content["color"].(string)), nil
	})
	_, need, err := s.CallToolWithInput(context.Background(), "colour", nil, nil)
	if err != nil || need == nil {
		t.Fatal(need, err)
	}
	resp, _, err := s.CallToolWithInput(context.Background(), "colour", nil, &ToolInput{
		Responses: map[string]*ElicitResult{"c": {Action: ElicitAccept, Content: map[string]any{}}}, State: need.State})
	if err != nil || inputText(t, resp) != "blue" {
		t.Fatalf("default not filled: %v %v", resp, err)
	}
	if seenCaps != nil {
		t.Fatalf("tool saw made-up client capabilities %v", seenCaps)
	}
}

// A remote's question that cannot be tied to a call is never guessed onto a
// call whose questions go to an application's user.
func TestRelayFor_NoGuessForApplicationCalls(t *testing.T) {
	c := NewClient("http://example.invalid", nil, "up")
	untrack := c.trackRelay("1", &elicitRelay{application: true})
	if r := c.relayFor(nil, false); r != nil {
		t.Fatal("unknown question guessed onto an application's call")
	}
	untrack()
	untrack = c.trackRelay("2", &elicitRelay{})
	defer untrack()
	if r := c.relayFor(nil, false); r == nil {
		t.Fatal("the only forwarded call no longer gets an unknown question")
	}
}
