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
)

// Remember and Recall: work done before Elicit, carried to the 2026-07-28
// retry in requestState instead of being done again.

// newRememberServer registers "lookup", which does an expensive lookup (counted
// in lookups) before asking two questions, keeping the lookup with Remember.
func newRememberServer(t *testing.T, lookups *atomic.Int32, rememberErrs chan error) *Server {
	t.Helper()
	s := NewServer("remember-test", "1")
	s.RegisterTool(NewTool("lookup", "looks up, then asks twice", String("q", "query")), func(ctx context.Context, req *ToolRequest) (*ToolResponse, error) {
		q, _ := req.String("q")
		var found struct {
			Answer string `json:"answer"`
		}
		ok, err := Recall(ctx, "found", &found)
		if err != nil {
			return nil, err
		}
		if !ok {
			lookups.Add(1)
			found.Answer = "result for " + q
			if err := Remember(ctx, "found", found); err != nil && rememberErrs != nil {
				rememberErrs <- err
			}
		}
		first, err := Elicit(ctx, ElicitForm{Key: "first", Message: "First?", Schema: testNameSchema})
		if err != nil {
			return nil, err
		}
		second, err := Elicit(ctx, ElicitForm{Key: "second", Message: "Second?", Schema: testNameSchema})
		if err != nil {
			return nil, err
		}
		return NewToolResponseText(found.Answer + ": " + describeElicit(first) + "/" + describeElicit(second)), nil
	})
	return s
}

// The lookup runs once across all three rounds of the request.
func TestRemember_CarriedAcrossRounds(t *testing.T) {
	var lookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(newRememberServer(t, &lookups, nil).HandleRequest))
	defer srv.Close()

	call := map[string]any{"name": "lookup", "arguments": map[string]any{"q": "acme"}}
	_, state1 := inputRequired(t, modernElicitCall(t, srv.URL, "tools/call", call, elicitCaps))
	call["inputResponses"], call["requestState"] = map[string]any{"first": accept("one")}, state1
	_, state2 := inputRequired(t, modernElicitCall(t, srv.URL, "tools/call", call, elicitCaps))
	call["inputResponses"], call["requestState"] = map[string]any{"second": accept("two")}, state2
	text, _ := toolText(t, modernElicitCall(t, srv.URL, "tools/call", call, elicitCaps))
	if text != "result for acme: accept one/accept two" {
		t.Fatalf("got %q", text)
	}
	if n := lookups.Load(); n != 1 {
		t.Fatalf("looked up %d times, want 1", n)
	}

	// A new request (no requestState) starts afresh.
	if _, state := inputRequired(t, modernElicitCall(t, srv.URL, "tools/call",
		map[string]any{"name": "lookup", "arguments": map[string]any{"q": "acme"}}, elicitCaps)); state == "" {
		t.Fatal("no state")
	}
	if n := lookups.Load(); n != 2 {
		t.Fatalf("a new request looked up %d times in all, want 2", n)
	}
}

// With a shared key the retry may land on another instance, which recalls the
// value instead of looking it up.
func TestRemember_AcrossInstances(t *testing.T) {
	var lookupsA, lookupsB atomic.Int32
	a, b := newRememberServer(t, &lookupsA, nil), newRememberServer(t, &lookupsB, nil)
	shared := []byte("shared-secret-shared-secret-shared")
	a.SetRequestStateKey(shared)
	b.SetRequestStateKey(shared)
	srvA := httptest.NewServer(http.HandlerFunc(a.HandleRequest))
	srvB := httptest.NewServer(http.HandlerFunc(b.HandleRequest))
	defer srvA.Close()
	defer srvB.Close()

	call := map[string]any{"name": "lookup", "arguments": map[string]any{"q": "acme"}}
	_, state := inputRequired(t, modernElicitCall(t, srvA.URL, "tools/call", call, elicitCaps))
	call["inputResponses"], call["requestState"] = map[string]any{"first": accept("one"), "second": accept("two")}, state
	text, _ := toolText(t, modernElicitCall(t, srvB.URL, "tools/call", call, elicitCaps))
	if text != "result for acme: accept one/accept two" {
		t.Fatalf("got %q", text)
	}
	if lookupsA.Load() != 1 || lookupsB.Load() != 0 {
		t.Fatalf("lookups A=%d B=%d, want 1 and 0", lookupsA.Load(), lookupsB.Load())
	}
}

// The kept value is under the state's signature: changing it is refused, and
// it cannot be carried to a request with other arguments.
func TestRemember_StateIsBound(t *testing.T) {
	var lookups atomic.Int32
	s := newRememberServer(t, &lookups, nil)
	key := []byte("0123456789abcdef0123456789abcdef")
	s.SetRequestStateKey(key)
	srv := httptest.NewServer(http.HandlerFunc(s.HandleRequest))
	defer srv.Close()

	call := map[string]any{"name": "lookup", "arguments": map[string]any{"q": "acme"}}
	_, state := inputRequired(t, modernElicitCall(t, srv.URL, "tools/call", call, elicitCaps))
	payload, err := verifyRequestState(key, state)
	if err != nil {
		t.Fatal(err)
	}
	if string(payload.X["kept:found"]) != `{"answer":"result for acme"}` {
		t.Fatalf("state carries %v", payload.X)
	}

	// Tampered: re-encoded with another value but the old signature.
	payload.X["kept:found"] = json.RawMessage(`{"answer":"forged"}`)
	forged := signRequestState([]byte("not the server's key, not at all!"), payload)
	call["inputResponses"], call["requestState"] = map[string]any{"first": accept("one")}, forged
	if code, _ := wireError(t, modernElicitCall(t, srv.URL, "tools/call", call, elicitCaps)); code != ErrorCodeInvalidParams {
		t.Fatal("forged state accepted")
	}

	// Another request's arguments.
	other := map[string]any{"name": "lookup", "arguments": map[string]any{"q": "other"},
		"inputResponses": map[string]any{"first": accept("one")}, "requestState": state}
	if code, details := wireError(t, modernElicitCall(t, srv.URL, "tools/call", other, elicitCaps)); code != ErrorCodeInvalidParams ||
		!strings.Contains(details, "different request") {
		t.Fatalf("state carried to another request: %d %s", code, details)
	}
}

// Where there is no retry to carry it to, Remember says so and Recall finds
// nothing.
func TestRemember_Unsupported(t *testing.T) {
	var found string
	if err := Remember(context.Background(), "x", 1); !errors.Is(err, ErrElicitationUnsupported) {
		t.Fatalf("outside a request: err = %v", err)
	}
	if ok, err := Recall(context.Background(), "x", &found); ok || err != nil {
		t.Fatalf("outside a request: %v %v", ok, err)
	}

	s := NewServer("x", "1")
	params := json.RawMessage(`{"name":"x"}`)
	noCaps, _, _ := s.beginElicitation(withModernClientContext(context.Background(), map[string]any{}, nil), "tools/call", params, true, "", nil)
	if err := Remember(noCaps, "x", 1); !errors.Is(err, ErrElicitationUnsupported) {
		t.Fatalf("2026-07-28 without elicitation: err = %v", err)
	}
	legacy, _, _ := s.beginElicitation(context.Background(), "tools/call", params, false, MCPProtocolVersionLatest, nil)
	if err := Remember(legacy, "x", 1); !errors.Is(err, ErrElicitationUnsupported) {
		t.Fatalf("2025-x: err = %v", err)
	}
	if ok, err := Recall(legacy, "x", &found); ok || err != nil {
		t.Fatalf("2025-x: %v %v", ok, err)
	}

	// The tool still works, with Remember's error ignored.
	var lookups atomic.Int32
	errs := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(newRememberServer(t, &lookups, errs).HandleRequest))
	defer srv.Close()
	modernElicitCall(t, srv.URL, "tools/call", map[string]any{"name": "lookup", "arguments": map[string]any{"q": "a"}}, map[string]any{})
	if err := <-errs; !errors.Is(err, ErrElicitationUnsupported) {
		t.Fatalf("tool without elicitation: err = %v", err)
	}
}

func TestRemember_Checks(t *testing.T) {
	s := NewServer("x", "1")
	ctx, _, _ := s.beginElicitation(withModernClientContext(context.Background(), elicitCaps, nil), "tools/call", json.RawMessage(`{"name":"x"}`), true, "", nil)
	if err := Remember(ctx, "", 1); err == nil {
		t.Fatal("empty name accepted")
	}
	if err := Remember(ctx, "ch", make(chan int)); err == nil {
		t.Fatal("a value JSON cannot encode was accepted")
	}

	if err := Remember(ctx, "n", map[string]int{"a": 1}); err != nil {
		t.Fatal(err)
	}
	var n map[string]int
	if ok, err := Recall(ctx, "n", &n); !ok || err != nil || n["a"] != 1 {
		t.Fatalf("same run: %v %v %v", ok, err, n)
	}
	var wrong string
	if ok, err := Recall(ctx, "n", &wrong); ok || err == nil {
		t.Fatalf("decoded into the wrong type: %v %v", ok, err)
	}
	if err := Remember(ctx, "n", map[string]int{"a": 2}); err != nil {
		t.Fatal(err)
	}
	if _, _ = Recall(ctx, "n", &n); n["a"] != 2 {
		t.Fatalf("replaced value = %v", n)
	}

	// Names are kept apart from federated calls' slots.
	if err := Remember(ctx, "relay-1", "mine"); err != nil {
		t.Fatal(err)
	}
	run := elicitationFrom(ctx)
	if _, ok := run.recall(run.nextRelaySlot()); ok {
		t.Fatal("Remember's value read back as a federated call's slot")
	}
}
