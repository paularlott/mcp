package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// A session keeps what its client can be asked (SessionCapabilityStore), so
// an instance that never saw the client's initialize can still ask it,
// provided the session's requests (and the client's answer) reach it.

// twoInstances serves a and b behind a router that sends initialize (no
// session yet) to a and every request carrying a session to b.
func twoInstances(t *testing.T, a, b *Server) string {
	t.Helper()
	sa := httptest.NewServer(legacyOnlyHandler(a))
	sb := httptest.NewServer(legacyOnlyHandler(b))
	t.Cleanup(func() { sa.Close(); sb.Close() })
	ua, _ := url.Parse(sa.URL)
	ub, _ := url.Parse(sb.URL)
	pa, pb := httputil.NewSingleHostReverseProxy(ua), httputil.NewSingleHostReverseProxy(ub)
	pa.FlushInterval, pb.FlushInterval = -1, -1
	lb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerSessionID) != "" {
			pb.ServeHTTP(w, r)
			return
		}
		pa.ServeHTTP(w, r)
	}))
	t.Cleanup(lb.Close)
	return lb.URL
}

func askingInstance(t *testing.T, sm SessionManager) *Server {
	t.Helper()
	s := NewServer("ask", "1")
	s.SetSessionManager(sm)
	s.SetSessionsOptional(true)
	s.RegisterTool(NewTool("ask", "asks"), func(ctx context.Context, req *ToolRequest) (*ToolResponse, error) {
		res, err := Elicit(ctx, ElicitForm{Key: "name", Message: "Your name?", Schema: testNameSchema})
		if err != nil {
			return NewToolResponseText("cannot ask: " + err.Error()), nil
		}
		return NewToolResponseText(describeElicit(res)), nil
	})
	t.Cleanup(s.Shutdown)
	return s
}

func askOnce(t *testing.T, url string) string {
	t.Helper()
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
	resp, err := c.CallTool(ctx, "ask", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Content[0].Text
}

func TestSessionCapabilitiesLetAnotherInstanceAsk(t *testing.T) {
	key := []byte("a key both instances share, 32b+")
	a := askingInstance(t, NewJWTSessionManager(key, time.Hour))
	b := askingInstance(t, NewJWTSessionManager(key, time.Hour))
	if got := askOnce(t, twoInstances(t, a, b)); got != "accept Sam" {
		t.Fatalf("instance B could not ask a client that initialized on A: %q", got)
	}
}

// plainSessions hides the JWT manager's SessionCapabilityStore.
type plainSessions struct{ SessionManager }

func TestWithoutSessionCapabilitiesOnlyTheFirstInstanceCanAsk(t *testing.T) {
	key := []byte("a key both instances share, 32b+")
	a := askingInstance(t, plainSessions{NewJWTSessionManager(key, time.Hour)})
	b := askingInstance(t, plainSessions{NewJWTSessionManager(key, time.Hour)})
	if got := askOnce(t, twoInstances(t, a, b)); got == "accept Sam" {
		t.Fatal("instance B asked without knowing the client could be asked")
	}
}

// Only the elicitation capability is kept, signed into the token.
func TestJWTSessionKeepsOnlyElicitation(t *testing.T) {
	m := NewJWTSessionManager([]byte("a key both instances share, 32b+"), time.Hour)
	id, err := m.CreateSessionWithCapabilities(context.Background(), "2025-11-25", false, map[string]any{
		"elicitation": map[string]any{"form": map[string]any{}}, "roots": map[string]any{"listChanged": true}})
	if err != nil {
		t.Fatal(err)
	}
	version, caps, err := m.SessionCapabilities(context.Background(), id)
	if err != nil || version != "2025-11-25" || caps["elicitation"] == nil || caps["roots"] != nil {
		t.Fatalf("got %q %v %v", version, caps, err)
	}
	other := NewJWTSessionManager([]byte("another key entirely, also 32b+!"), time.Hour)
	if _, _, err := other.SessionCapabilities(context.Background(), id); err == nil {
		t.Fatal("capabilities read from a session another key signed")
	}
	// A session without the capability keeps none.
	plain, _ := m.CreateSession(context.Background(), "2025-11-25", false)
	if _, caps, err := m.SessionCapabilities(context.Background(), plain); err != nil || caps != nil {
		t.Fatalf("plain session: %v %v", caps, err)
	}
}

// roundRobin alternates every request between the instances, with no regard
// for sessions.
func roundRobin(t *testing.T, servers ...*Server) string {
	t.Helper()
	var proxies []*httputil.ReverseProxy
	for _, s := range servers {
		srv := httptest.NewServer(legacyOnlyHandler(s))
		t.Cleanup(srv.Close)
		u, _ := url.Parse(srv.URL)
		p := httputil.NewSingleHostReverseProxy(u)
		p.FlushInterval = -1
		proxies = append(proxies, p)
	}
	var n atomic.Uint32
	lb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxies[int(n.Add(1))%len(proxies)].ServeHTTP(w, r)
	}))
	t.Cleanup(lb.Close)
	return lb.URL
}

// With an answer relay, an answer that reaches the wrong instance is passed
// to the one waiting for it: routing by session is not needed.
func TestAnswerRelayAcrossInstances(t *testing.T) {
	key := []byte("a key both instances share, 32b+")
	a := askingInstance(t, NewJWTSessionManager(key, time.Hour))
	b := askingInstance(t, NewJWTSessionManager(key, time.Hour))
	var relayed atomic.Int32
	bus := func(ctx context.Context, answer RelayedAnswer) {
		relayed.Add(1)
		for _, s := range []*Server{a, b} {
			go s.DeliverRelayedAnswer(answer)
		}
	}
	a.SetAnswerRelay(bus)
	b.SetAnswerRelay(bus)
	lb := roundRobin(t, a, b)
	for i := 0; i < 6; i++ {
		if got := askOnce(t, lb); got != "accept Sam" {
			t.Fatalf("client %d: %q", i, got)
		}
	}
	if relayed.Load() == 0 {
		t.Fatal("no answer needed relaying; the test proves nothing")
	}
}

func TestDeliverRelayedAnswerChecks(t *testing.T) {
	s := askingInstance(t, NewJWTSessionManager([]byte("a key both instances share, 32b+"), time.Hour))
	s.recordHTTPPeer("sess", "2025-11-25", elicitCaps)
	s.peersMu.Lock()
	p := s.peers["sess"]
	s.peersMu.Unlock()
	ch := p.await(`"q1"`, "alice")
	answer := json.RawMessage(`{"jsonrpc":"2.0","id":"q1","result":{"action":"decline"}}`)

	for name, a := range map[string]RelayedAnswer{
		"another principal": {SessionID: "sess", Principal: "bob", Message: answer},
		"another session":   {SessionID: "other", Principal: "alice", Message: answer},
		"no id":             {SessionID: "sess", Principal: "alice", Message: json.RawMessage(`{"result":{}}`)},
		"not json":          {SessionID: "sess", Principal: "alice", Message: json.RawMessage(`nope`)},
	} {
		if s.DeliverRelayedAnswer(a) {
			t.Fatalf("%s: delivered", name)
		}
	}
	if !s.DeliverRelayedAnswer(RelayedAnswer{SessionID: "sess", Principal: "alice", Message: answer}) {
		t.Fatal("the right answer was not delivered")
	}
	if got := string(<-ch); got != string(answer) {
		t.Fatalf("waiter got %s", got)
	}
}
