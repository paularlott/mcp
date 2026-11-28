package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

func inprocessServer(t *testing.T, lookups *atomic.Int32) *Server {
	t.Helper()
	s := newRememberServer(t, lookups, nil)
	s.RegisterTool(NewTool("plain", "asks nothing"), func(ctx context.Context, req *ToolRequest) (*ToolResponse, error) {
		return NewToolResponseText("plain " + map[bool]string{true: "can ask", false: "cannot ask"}[ElicitationSupported(ctx)]), nil
	})
	s.RegisterTool(NewTool("ask", "asks for a name"), func(ctx context.Context, req *ToolRequest) (*ToolResponse, error) {
		res, err := Elicit(ctx, ElicitForm{Key: "name", Message: "Your name?", Schema: testNameSchema})
		if err != nil {
			return nil, err
		}
		return NewToolResponseText(describeElicit(res)), nil
	})
	return s
}

func acceptName(name string) *ElicitResult {
	return &ElicitResult{Action: ElicitAccept, Content: map[string]any{"name": name}}
}

func inputText(t *testing.T, resp *ToolResponse) string {
	t.Helper()
	if resp == nil || len(resp.Content) == 0 {
		t.Fatalf("no response: %v", resp)
	}
	return resp.Content[0].Text
}

// The questions come back to the caller, and the answers with the State
// finish the call; work kept with Remember is not done again.
func TestCallToolWithInput_RoundTrips(t *testing.T) {
	var lookups atomic.Int32
	s := inprocessServer(t, &lookups)
	ctx := context.Background()
	args := map[string]any{"q": "acme"}

	resp, need, err := s.CallToolWithInput(ctx, "lookup", args, nil)
	if err != nil || resp != nil || need == nil {
		t.Fatalf("first call: %v %v %v", resp, need, err)
	}
	if q := need.Requests["first"]; q.Message != "First?" || q.Schema["type"] != "object" || len(need.Requests) != 1 || need.State == "" {
		t.Fatalf("asked %+v", need)
	}

	_, need, err = s.CallToolWithInput(ctx, "lookup", args, &ToolInput{Responses: map[string]*ElicitResult{"first": acceptName("one")}, State: need.State})
	if err != nil || need == nil || need.Requests["second"].Message != "Second?" {
		t.Fatalf("second round: %+v %v", need, err)
	}
	resp, need, err = s.CallToolWithInput(ctx, "lookup", args, &ToolInput{Responses: map[string]*ElicitResult{"second": {Action: ElicitDecline}}, State: need.State})
	if err != nil || need != nil {
		t.Fatalf("last round: %+v %v", need, err)
	}
	if got := inputText(t, resp); got != "result for acme: accept one/decline <nil>" {
		t.Fatalf("got %q", got)
	}
	if lookups.Load() != 1 {
		t.Fatalf("looked up %d times", lookups.Load())
	}

	// A tool that asks nothing answers at once, and could have asked.
	resp, need, err = s.CallToolWithInput(ctx, "plain", nil, nil)
	if err != nil || need != nil || inputText(t, resp) != "plain can ask" {
		t.Fatalf("plain: %v %v %v", resp, need, err)
	}
	// Plain CallTool still cannot ask.
	if resp, err := s.CallTool(ctx, "plain", nil); err != nil || inputText(t, resp) != "plain cannot ask" {
		t.Fatalf("CallTool: %v %v", resp, err)
	}
}

func TestCallToolWithInput_StateChecks(t *testing.T) {
	s := inprocessServer(t, &atomic.Int32{})
	alice := WithTokenInfo(context.Background(), &TokenInfo{Subject: "alice"})
	_, need, err := s.CallToolWithInput(alice, "ask", nil, nil)
	if err != nil || need == nil {
		t.Fatal(need, err)
	}
	answer := map[string]*ElicitResult{"name": acceptName("A")}

	for name, tc := range map[string]struct {
		ctx   context.Context
		tool  string
		args  map[string]any
		state string
		want  string
	}{
		"another principal": {WithTokenInfo(context.Background(), &TokenInfo{Subject: "bob"}), "ask", nil, need.State, "different principal"},
		"another tool":      {alice, "plain", nil, need.State, "different request"},
		"other arguments":   {alice, "ask", map[string]any{"x": 1}, need.State, "different request"},
		"tampered":          {alice, "ask", nil, need.State + "x", "integrity"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := s.CallToolWithInput(tc.ctx, tc.tool, tc.args, &ToolInput{Responses: answer, State: tc.state})
			if !errors.Is(err, ErrInvalidElicitationResult) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}

	// A malformed answer is refused; a nil one too.
	if _, _, err := s.CallToolWithInput(alice, "ask", nil, &ToolInput{Responses: map[string]*ElicitResult{"name": {Action: ElicitAccept, Content: map[string]any{"name": 7}}}, State: need.State}); !errors.Is(err, ErrInvalidElicitationResult) {
		t.Fatalf("bad answer: %v", err)
	}
	if _, _, err := s.CallToolWithInput(alice, "ask", nil, &ToolInput{Responses: map[string]*ElicitResult{"name": nil}, State: need.State}); !errors.Is(err, ErrInvalidElicitationResult) {
		t.Fatalf("nil answer: %v", err)
	}
	// The right one works.
	resp, _, err := s.CallToolWithInput(alice, "ask", nil, &ToolInput{Responses: answer, State: need.State})
	if err != nil || inputText(t, resp) != "accept A" {
		t.Fatalf("answered: %v %v", resp, err)
	}
}

// A federated remote's questions reach the in-process caller, in both of the
// remote's eras.
func TestCallToolWithInput_Federated(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{true: "legacy remote", false: "modern remote"}[legacy], func(t *testing.T) {
			c := upstreamClient(t, newUpstream(t, nil), "http", legacy)
			p := newProxy(t, registerRemote(c))
			ctx := context.Background()
			resp, need, err := p.s.CallToolWithInput(ctx, "up__remote_two", nil, nil)
			for round := 0; need != nil && round < 4; round++ {
				answers := map[string]*ElicitResult{}
				for key, q := range need.Requests {
					answers[key] = acceptName(strings.TrimSuffix(q.Message, "?"))
				}
				resp, need, err = p.s.CallToolWithInput(ctx, "up__remote_two", nil, &ToolInput{Responses: answers, State: need.State})
			}
			if err != nil || need != nil {
				t.Fatalf("%+v %v", need, err)
			}
			if got := inputText(t, resp); got != "remote got accept First/accept Second" {
				t.Fatalf("got %q", got)
			}
		})
	}
}

// recordingHandler answers every question with answer and records them.
func recordingHandler(asked *[]string, answer func(ElicitationRequest) (*ElicitResult, error)) ElicitationHandler {
	return func(ctx context.Context, req ElicitationRequest) (*ElicitResult, error) {
		*asked = append(*asked, req.Message)
		return answer(req)
	}
}

// With WithElicitationHandler, the application answers while the call
// waits: the tool runs once.
func TestWithElicitationHandler_AnswersInTheCall(t *testing.T) {
	var lookups atomic.Int32
	s := inprocessServer(t, &lookups)
	var asked []string
	ctx := WithElicitationHandler(context.Background(), recordingHandler(&asked, func(req ElicitationRequest) (*ElicitResult, error) {
		return acceptName("from " + req.Message), nil
	}))

	resp, err := s.CallTool(ctx, "lookup", map[string]any{"q": "acme"})
	if err != nil || inputText(t, resp) != "result for acme: accept from First?/accept from Second?" {
		t.Fatalf("lookup: %v %v", resp, err)
	}
	if lookups.Load() != 1 || len(asked) != 2 {
		t.Fatalf("lookups %d, asked %v", lookups.Load(), asked)
	}
	if resp, err := s.CallTool(ctx, "plain", nil); err != nil || inputText(t, resp) != "plain can ask" {
		t.Fatalf("plain: %v %v", resp, err)
	}
	// Remember has no re-run to keep anything for.
	if err := Remember(ctx, "x", 1); !errors.Is(err, ErrElicitationUnsupported) {
		t.Fatalf("Remember: %v", err)
	}
}

func TestWithElicitationHandler_Answers(t *testing.T) {
	s := inprocessServer(t, &atomic.Int32{})
	for name, tc := range map[string]struct {
		answer  func(ElicitationRequest) (*ElicitResult, error)
		want    string
		wantErr error
	}{
		"decline":       {func(ElicitationRequest) (*ElicitResult, error) { return &ElicitResult{Action: ElicitDecline}, nil }, "decline <nil>", nil},
		"nil is cancel": {func(ElicitationRequest) (*ElicitResult, error) { return nil, nil }, "cancel <nil>", nil},
		"wrong type": {func(ElicitationRequest) (*ElicitResult, error) {
			return &ElicitResult{Action: ElicitAccept, Content: map[string]any{"name": 7}}, nil
		}, "", ErrInvalidElicitationResult},
		"timeout": {func(ElicitationRequest) (*ElicitResult, error) { return nil, ErrElicitationTimeout }, "", ErrElicitationTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			var asked []string
			ctx := WithElicitationHandler(context.Background(), recordingHandler(&asked, tc.answer))
			resp, err := s.CallTool(ctx, "ask", nil)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || inputText(t, resp) != tc.want {
				t.Fatalf("got %v %v, want %q", resp, err, tc.want)
			}
		})
	}

	// Defaults fill what the answer leaves out.
	s.RegisterTool(NewTool("defaults", "asks with a default"), func(ctx context.Context, req *ToolRequest) (*ToolResponse, error) {
		res, err := Elicit(ctx, ElicitForm{Message: "?", Schema: map[string]any{"type": "object", "properties": map[string]any{
			"approve": map[string]any{"type": "boolean", "default": false},
			"name":    map[string]any{"type": "string"},
		}}})
		if err != nil {
			return nil, err
		}
		return NewToolResponseText(fmt.Sprint(res.Content["approve"], " ", res.Content["name"])), nil
	})
	var asked []string
	ctx := WithElicitationHandler(context.Background(), recordingHandler(&asked, func(ElicitationRequest) (*ElicitResult, error) {
		return &ElicitResult{Action: ElicitAccept, Content: map[string]any{"name": "Jo"}}, nil
	}))
	if resp, err := s.CallTool(ctx, "defaults", nil); err != nil || inputText(t, resp) != "false Jo" {
		t.Fatalf("defaults: %v %v", resp, err)
	}
}

// A federated remote's questions reach the handler, in both of its eras.
func TestWithElicitationHandler_Federated(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{true: "legacy remote", false: "modern remote"}[legacy], func(t *testing.T) {
			c := upstreamClient(t, newUpstream(t, nil), "http", legacy)
			p := newProxy(t, registerRemote(c))
			var asked []string
			ctx := WithElicitationHandler(context.Background(), recordingHandler(&asked, func(req ElicitationRequest) (*ElicitResult, error) {
				return acceptName(strings.TrimSuffix(req.Message, "?")), nil
			}))
			resp, err := p.s.CallTool(ctx, "up__remote_two", nil)
			if err != nil || inputText(t, resp) != "remote got accept First/accept Second" {
				t.Fatalf("got %v %v (asked %v)", resp, err, asked)
			}
		})
	}
}

// An MCP client's own request is answered by the client, not the handler.
func TestWithElicitationHandler_ProtocolTakesPrecedence(t *testing.T) {
	s := inprocessServer(t, &atomic.Int32{})
	called := false
	ctx := WithElicitationHandler(context.Background(), func(context.Context, ElicitationRequest) (*ElicitResult, error) {
		called = true
		return acceptName("handler"), nil
	})
	_, need, err := s.CallToolWithInput(ctx, "ask", nil, nil)
	if err != nil || need == nil || called {
		t.Fatalf("need %v, err %v, handler called %v", need, err, called)
	}
}
