package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// In-process elicitation: an application that calls tools itself (a chat UI
// running the model's tool calls through CallTool) can be asked the
// questions those tools put with Elicit, as a 2026-07-28 client is.
//
// CallToolWithInput runs the call the way a 2026-07-28 tools/call runs: when
// the tool asks, the call ends with an InputRequired holding the questions
// and a signed State instead of a result; the application asks its user and
// calls again with the same name and arguments, the answers and the State.
// The tool runs again from the top and finds the answers (see Elicit,
// Remember). A remote server's questions reach the application the same way
// when the tool is a federated one (RegisterRemoteServer, NewRemoteProvider).
//
// The State is bound to the tool name and arguments, to the user (see
// WithInputPrincipal), and to in-process calls: an MCP client's tools/call
// will not take it, nor this one an MCP client's. It expires after
// SetRequestStateTTL; a State that fails any check is an error. It is
// signed, not encrypted: it holds the user's answers so far and whatever the
// tool kept with Remember, so hand it only to the user it belongs to.
//
// Like a client, the application answers with complete values; properties
// an accepted answer leaves out that have a default are filled with it.

// inprocessToolsCall labels in-process State, so it is never accepted for a
// tools/call from an MCP client, nor the reverse.
const inprocessToolsCall = "tools/call (in-process)"

type inputPrincipalKey struct{}

// WithInputPrincipal names the user CallToolWithInput's State belongs to,
// for an application whose users are not authenticated through the MCP
// library: a State issued under one principal is refused under another.
// Without it the principal is ctx's TokenInfo Subject (WithTokenInfo), and
// without either the State is bound to no user, so any caller holding it
// can answer with it. Multi-user applications must set one or the other.
func WithInputPrincipal(ctx context.Context, principal string) context.Context {
	return context.WithValue(ctx, inputPrincipalKey{}, principal)
}

// inputPrincipal is the principal CallToolWithInput binds State to.
func inputPrincipal(ctx context.Context) string {
	if p, _ := ctx.Value(inputPrincipalKey{}).(string); p != "" {
		return "app:" + p
	}
	return principalOf(ctx)
}

// InputRequest is one question a tool asked: Message and a requestedSchema
// (a flat object of primitive properties, which may carry defaults).
type InputRequest struct {
	Message string         `json:"message"`
	Schema  map[string]any `json:"requestedSchema"`
}

// InputRequired is what a call needs before it can finish: the questions,
// keyed by the name each answer must come back under, and the State to send
// back with the answers.
type InputRequired struct {
	Requests map[string]InputRequest `json:"inputRequests"`
	State    string                  `json:"requestState"`
}

// ToolInput answers an InputRequired: an answer per question key (every
// question asked so far need not be answered again; State carries earlier
// answers) and the State it came with.
type ToolInput struct {
	Responses map[string]*ElicitResult
	State     string
}

// CallToolWithInput is CallTool for a caller that can ask its user (see
// above). input is nil on the first call. Exactly one of the response, the
// InputRequired or the error is set: while a question is open, whatever the
// tool returned is discarded.
func (s *Server) CallToolWithInput(ctx context.Context, name string, args map[string]any, input *ToolInput) (*ToolResponse, *InputRequired, error) {
	if args == nil {
		args = map[string]any{}
	}
	params := map[string]any{"name": name, "arguments": args}
	if input != nil {
		responses := make(map[string]any, len(input.Responses))
		for k, res := range input.Responses {
			if res == nil {
				return nil, nil, fmt.Errorf("%w: no answer under %q", ErrInvalidElicitationResult, k)
			}
			responses[k] = elicitResultWire(res)
		}
		params["inputResponses"] = responses
		if input.State != "" {
			params["requestState"] = input.State
		}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, nil, fmt.Errorf("mcp: arguments: %w", err)
	}

	// The caller can answer form questions; its capabilities are given to
	// the run directly, leaving ctx's client capabilities and info alone.
	m, perr := s.newMRTRFor(ctx, inprocessToolsCall, raw, map[string]any{"elicitation": map[string]any{}}, inputPrincipal(ctx), true)
	if perr != nil {
		return nil, nil, inputError(perr)
	}
	run := &elicitationRun{mrtr: m}
	ctx = withElicitation(ctx, run)
	resp, callErr := s.CallTool(ctx, name, args)
	pending, wireErr := run.outcome()
	if wireErr != nil {
		return nil, nil, inputError(wireErr)
	}
	if pending != nil {
		return nil, inputRequiredFromWire(pending), nil
	}
	if errors.Is(callErr, ErrElicitationPending) {
		// Pending with nothing to ask cannot happen; never report it as a result.
		return nil, nil, fmt.Errorf("mcp: tool %q is waiting for input it did not ask for", name)
	}
	return resp, nil, callErr
}

// inputRequiredFromWire converts the InputRequiredResult the run built.
func inputRequiredFromWire(wire map[string]any) *InputRequired {
	out := &InputRequired{Requests: map[string]InputRequest{}}
	out.State, _ = wire["requestState"].(string)
	requests, _ := wire["inputRequests"].(map[string]any)
	for key, r := range requests {
		rm, _ := r.(map[string]any)
		p, _ := rm["params"].(map[string]any)
		message, _ := p["message"].(string)
		schema, _ := p["requestedSchema"].(map[string]any)
		out.Requests[key] = InputRequest{Message: message, Schema: schema}
	}
	return out
}

// inputError is a protocol error about the answers or State: wraps
// ErrInvalidElicitationResult so callers can tell it from a tool failure.
func inputError(e *MCPError) error {
	msg := e.Message
	if d, ok := e.Data.(map[string]any); ok {
		if details, _ := d["details"].(string); details != "" {
			msg += ": " + details
		}
	}
	return fmt.Errorf("%w: %s", ErrInvalidElicitationResult, msg)
}

// Answering in the application while the call waits.
//
// An application that runs tools itself and can put a question to its user
// while the call is still running (a chat whose server-side tool loop streams
// to the browser, say) attaches its own ElicitationHandler to the call's
// context with WithElicitationHandler. Elicit then asks it directly and waits
// for the answer, as on 2025-x: the tool runs once. A federated remote's
// questions reach it the same way, and ElicitationSupported is true.
//
// The protocol's own exchange takes precedence: inside a tools/call from an
// MCP client, the client is asked, never the handler. Remember is not
// needed and reports ErrElicitationUnsupported, as there is no re-run.

type applicationElicitationKey struct{}

// WithElicitationHandler makes fn answer the questions of calls made with
// the returned context (CallTool and anything it calls). fn is called with
// the asking call's context, the question's message and its requestedSchema,
// and should wait for the user: an ElicitAccept with the values, ElicitDecline
// or ElicitCancel. Properties fn leaves out that have a default are filled
// with it, and the answer is checked against the schema. An error from fn is
// returned from Elicit (ErrElicitationTimeout when the user did not answer in
// time, say). fn gets a context that ends after DefaultElicitationTimeout
// when the call's own has no deadline, and must return when it ends. Pass nil
// to remove a handler.
func WithElicitationHandler(ctx context.Context, fn ElicitationHandler) context.Context {
	return context.WithValue(ctx, applicationElicitationKey{}, fn)
}

func applicationElicitationFrom(ctx context.Context) ElicitationHandler {
	fn, _ := ctx.Value(applicationElicitationKey{}).(ElicitationHandler)
	return fn
}

// askHandler puts one question to fn, within DefaultElicitationTimeout when
// ctx has no deadline of its own, so a handler that never answers cannot
// hold the call forever.
func askHandler(ctx context.Context, fn ElicitationHandler, f preparedForm) (*ElicitResult, error) {
	callCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, DefaultElicitationTimeout)
		defer cancel()
	}
	res, err := fn(callCtx, ElicitationRequest{Message: f.message, Schema: f.schema})
	if err != nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, ErrElicitationTimeout
	}
	return res, err
}

// elicitApplication asks fn each form in turn.
func elicitApplication(ctx context.Context, fn ElicitationHandler, forms []ElicitForm) ([]*ElicitResult, error) {
	prepared, err := (&elicitationRun{}).prepare(forms)
	if err != nil {
		return nil, err
	}
	out := make([]*ElicitResult, 0, len(prepared))
	for _, f := range prepared {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := askHandler(ctx, fn, f)
		if err != nil {
			return nil, err
		}
		if res == nil {
			res = &ElicitResult{Action: ElicitCancel}
		}
		switch res.Action {
		case ElicitAccept:
			content := withSchemaDefaults(f.schema, res.Content)
			if err := validateJSONSchema(f.schema, content); err != nil {
				return nil, fmt.Errorf("%w for %q: %v", ErrInvalidElicitationResult, f.key, err)
			}
			res = &ElicitResult{Action: ElicitAccept, Content: content}
		case ElicitDecline, ElicitCancel:
			res = &ElicitResult{Action: res.Action}
		default:
			return nil, fmt.Errorf("%w for %q: unknown action %q", ErrInvalidElicitationResult, f.key, res.Action)
		}
		out = append(out, res)
	}
	return out, nil
}
