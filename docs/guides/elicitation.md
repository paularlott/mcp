# Elicitation Guide

Elicitation lets a server ask the user, through the client, for structured
input while it handles a request: a confirmation before a destructive step, a
missing parameter, a choice between options. The library implements **form
mode** for every protocol revision that has elicitation, behind one call:

```go
res, err := mcp.Elicit(ctx, mcp.ElicitForm{
    Key:     "confirm_delete",
    Message: "Delete 42 files?",
    Schema: map[string]any{
        "type": "object",
        "properties": map[string]any{
            "confirm": map[string]any{"type": "boolean", "default": false},
        },
        "required": []string{"confirm"},
    },
})
```

Call it from a tool, prompt or resource handler with the handler's `ctx` (or
one derived from it). Tools reached through `execute_tool` and tools from a
`ToolProvider` get the same context, so they can elicit too.

## The result

```go
if err != nil {
    return nil, err // see "Errors" below; return ErrElicitationPending as is
}
switch res.Action {
case mcp.ElicitAccept:
    ok, _ := res.Content["confirm"].(bool)
    // ...
case mcp.ElicitDecline: // the user said no
case mcp.ElicitCancel:  // the user dismissed the form
}
```

`Content` is only set on accept, and has already been checked against your
schema (an answer that does not match is `ErrInvalidElicitationResult`).
Numbers decode as `float64`, multi-select answers as `[]any`.

## Schemas

The spec restricts `requestedSchema` to a flat object whose properties are
primitives. `Elicit` rejects anything else before asking:

| Property | Shape |
| --- | --- |
| text | `{"type": "string"}`, optional `minLength`, `maxLength`, `format` (`email`, `uri`, `date`, `date-time`), `default` |
| number | `{"type": "number"}` or `"integer"`, optional `minimum`, `maximum`, `default` |
| boolean | `{"type": "boolean"}`, optional `default` |
| single choice | `{"type": "string", "enum": [...]}`, or titled: `"oneOf": [{"const": "a", "title": "A"}, ...]` (legacy `enumNames` is accepted) |
| multiple choice | `{"type": "array", "items": {"type": "string", "enum": [...]}}`, or titled: `"items": {"anyOf": [{"const": ..., "title": ...}]}` |

Defaults (SEP-1034) and the titled and multi-select enums (SEP-1330) arrived
in 2025-11-25; a 2025-06-18 client may ignore them. Never ask for passwords,
API keys or other secrets through a form: the spec forbids it.

## How it works in each era

### 2025-06-18 and 2025-11-25: a request to the client

`Elicit` sends an `elicitation/create` request to the client and blocks until
the client answers.

- **Only when allowed.** The client must have declared the `elicitation`
  capability in `initialize` (an empty object means form mode only); a client
  that declared only `url` mode is not asked. 2025-03-26 has no elicitation.
  In each case `Elicit` returns `ErrElicitationUnsupported`.
- **Streamable HTTP.** The request goes on the originating request's response
  stream, which switches to SSE as soon as it is sent (as progress does), so the
  client must send `Accept: text/event-stream`; without it, or with
  `SetResponseStreaming` disabled, elicitation is unsupported for that
  request. The client POSTs its JSON-RPC response separately (answered 202),
  and the server routes it by id to the waiting handler in the same session.
  **Legacy HTTP elicitation needs session management** (`SetSessionManager`):
  without sessions the server can't tell one client from another, so it can't
  know what each declared or who is answering, and `Elicit` returns
  `ErrElicitationUnsupported`.
- **Who may answer.** A response is accepted only in the session the question
  went to, only from the same authenticated principal (`TokenInfo.Subject`,
  when the request passed `Protect` or carries `WithTokenInfo`), and only for
  the question's request id, which is random (128 bits). A response that
  fails any of these is dropped and the question keeps waiting for the real
  answer.
- **stdio.** The request is a line on stdout; the client's response line on
  stdin is routed back the same way.
- **Timeouts.** `SetElicitationTimeout` (default 10 minutes; a person is
  filling in a form) bounds the wait. When it passes, the server sends
  `notifications/cancelled` for its request and `Elicit` returns
  `ErrElicitationTimeout`. Make sure your HTTP server's `WriteTimeout` and any
  proxy allow a response stream that long; the stream sends keep-alive comments.
- **Cancellation.** If the client cancels the originating request (or closes
  its stream), `Elicit` returns the context's error and the waiting request is
  cleaned up. A response that arrives afterwards is dropped.

**Optional sessions.** Requiring a session refuses (400) any request
without an `MCP-Session-Id`, which breaks simple callers that never
`initialize`. `server.SetSessionsOptional(true)` serves those anonymously
instead (they just can't be asked), while a client that uses the session it
was given at `initialize` gets elicitation. An id that isn't a valid session
still gets 404.

**Deploying several instances.** Two things must hold across instances:

- *Any instance can ask.* A session manager that implements
  `SessionCapabilityStore`, as `JWTSessionManager` does, keeps what the
  client declared it can be asked in the session itself (signed into the
  token), so an instance can ask the client even though its `initialize`,
  which carries no session id yet, went to another one. Give every instance
  the same JWT signing key. With a session manager that doesn't keep
  capabilities, only the instance that served `initialize` can ask.
- *The answer reaches the waiting handler.* The client answers with a
  separate POST. Either route by `MCP-Session-Id` (for example by hashing
  it), so every request of a session reaches the same instance, or set an
  answer relay so any instance can take the answer:

```go
// On every instance: publish answers this instance isn't waiting for...
server.SetAnswerRelay(func(ctx context.Context, a mcp.RelayedAnswer) {
    payload, _ := json.Marshal(a)
    go bus.Publish(context.Background(), payload) // e.g. Redis pub/sub
})
// ...and deliver the ones the others publish.
bus.Subscribe(func(payload []byte) {
    var a mcp.RelayedAnswer
    if json.Unmarshal(payload, &a) == nil {
        server.DeliverRelayedAnswer(a) // false unless this instance is waiting for it
    }
})
```

  The relay is called only for an answer no handler on this instance is
  waiting for, before the client is sent its `202`, so it must not block
  (publish from a goroutine; the request's context ends with the request).
  `DeliverRelayedAnswer`
  gives it to the waiting handler only if the session, the request id and the
  principal that answered all match, so a stray or forged message is
  ignored. A `RelayedAnswer` carries the user's answer: pass it on, don't
  store or log it. `SetAnswerRelay(nil)` stops relaying.

### 2026-07-28: InputRequiredResult (multi round-trip requests)

2026-07-28 removes server-to-client requests. Instead, `tools/call`,
`prompts/get` and `resources/read` may answer with an `InputRequiredResult`:

```json
{
  "resultType": "input_required",
  "inputRequests": {
    "confirm_delete": {
      "method": "elicitation/create",
      "params": {"mode": "form", "message": "Delete 42 files?", "requestedSchema": {...}}
    }
  },
  "requestState": "..."
}
```

The client asks the user and retries the same request with
`inputResponses: {"confirm_delete": {"action": "accept", "content": {...}}}`
and the `requestState` it was given.

The library does this by **re-running your handler**:

1. First run: `Elicit` finds no answer and returns `ErrElicitationPending`.
   Your handler returns it (wrapped or not), and the library answers with an
   `InputRequiredResult` holding every question still open.
2. The retry runs the handler again from the top. This time `Elicit` finds
   the answer in `inputResponses` and returns it at once.

So on 2026-07-28 **everything before `Elicit` runs again on each retry, and
must be safe to repeat**: read, compute and validate before asking, and do
side effects (writes, payments, messages) after the last `Elicit`. A handler
that ignores `ErrElicitationPending` and returns a result anyway still gets
an `InputRequiredResult`: while a question is open, the handler's own result
is discarded.

**Keys must be deterministic.** `ElicitForm.Key` is the `inputRequests` key
the answer comes back under, so it must be the same on every run of the same
request. Leave it empty and questions are numbered in the order the handler
asks them (`elicitation-1`, `elicitation-2`, ...), which is deterministic as
long as the handler is. A key may be used once per request.

**Several questions.** A handler that asks one question after another needs
one round trip each; earlier answers travel in `requestState`, so the last
run sees them all even though the client only sends the newest. To ask
several at once, use `ElicitAll`:

```go
res, err := mcp.ElicitAll(ctx,
    mcp.ElicitForm{Key: "name", Message: "Your name?", Schema: nameSchema},
    mcp.ElicitForm{Key: "team", Message: "Your team?", Schema: teamSchema},
)
```

On 2026-07-28 both go into one `InputRequiredResult`; on 2025-x they are asked
in turn.

**Keeping work across the retry.** Work done before `Elicit` that you would
rather not repeat (a slow lookup, a model call) can be kept for the next run
with `Remember` and read back with `Recall`:

```go
var draft Draft
found, err := mcp.Recall(ctx, "draft", &draft)
if err != nil {
    return nil, err
}
if !found {
    draft = buildDraft(ctx, req) // the expensive part
    _ = mcp.Remember(ctx, "draft", draft)
}
res, err := mcp.Elicit(ctx, mcp.ElicitForm{Key: "confirm", Message: draft.Summary(), Schema: confirmSchema})
```

The value is JSON-encoded into `requestState`, so it reaches the next run on
any instance that shares the state key, and only the same request from the
same principal can bring it back. It lasts for the rest of the request's
rounds. It is signed, not encrypted: keep only what the client may see, and
keep it small, since the client sends it back on every retry. `Remember`
returns `ErrElicitationUnsupported` when there will be no retry to carry it
to (2025-x, or a client that declared no elicitation); `Recall` then reports
false, so the code above simply does the work each time.

Kept values are a cache, not a record: until the state expires, a client can
send an earlier round's `requestState` back, and with it earlier kept values.
Never let a recalled value authorize something on its own (a one-time token,
a confirmation, a price the user must not change).

**What the library enforces:**

- The client is only asked when the request's `_meta` `clientCapabilities`
  declare `elicitation` (form mode); otherwise `ErrElicitationUnsupported`.
- A missing answer gets a new `InputRequiredResult` re-requesting it rather
  than an error; answers to questions the server did not ask are ignored.
- A malformed `inputResponses` (not an object, or an answer that is not a
  valid result for its form) is a `-32602` error.
- `InputRequiredResult` is only ever sent on `tools/call`, `prompts/get` and
  `resources/read`.

### requestState

`requestState` passes through the client, so the spec treats it as
attacker-controlled. The library protects it with HMAC-SHA256 and binds it
to:

- the method and a digest of the request's params (everything except
  `_meta`, `inputResponses` and `requestState`), so state from one call
  cannot be replayed on another;
- an expiry, `SetRequestStateTTL` (default 10 minutes);
- the authenticated principal, `TokenInfo.Subject`, when the request carries
  one (see `Protect` and `WithTokenInfo`).

State that fails any check is rejected with `-32602` before the handler
runs. The state is signed, not encrypted: it carries the user's earlier
answers, which the client already knows. It bounds replay but does not make
a request single-use; enforce that yourself if an action must happen at most
once.

The key is random per process by default, so state from one instance is
rejected by another. For several instances, share a secret:

```go
server.SetRequestStateKey(secret) // 32 random bytes or more, the same on every instance
```

With that, a 2026-07-28 retry can land on any instance; no sticky routing is
needed.

**Cleaning up.** On 2025-x over HTTP the server keeps, per session, what the
client declared at `initialize`, and its resource subscriptions. A session
that ends with `DELETE` drops them at once; one that just goes away is
swept once idle: two hours without a request and no GET stream open (one
hour for subscriptions). The sweep runs on a timer only while there is
something to sweep; after `Shutdown`, a server still serving 2025-x clients
sweeps as new sessions arrive instead.

## Errors

| Error | Meaning |
| --- | --- |
| `ErrElicitationPending` | 2026-07-28: the question went to the client. Return it from the handler. |
| `ErrElicitationUnsupported` | The client cannot be asked (capability, revision or transport). Carry on without the input, or fail. |
| `ErrElicitationTimeout` | 2025-x: no answer within `SetElicitationTimeout`. |
| `ErrInvalidElicitationResult` | The answer is malformed or does not match the schema. |
| `*ElicitationError` | 2025-x: the client answered `elicitation/create` with a JSON-RPC error. |
| the context's error | The originating request was cancelled. |

Returned from a tool handler, any of these but `ErrElicitationPending`
becomes a tool execution error (`isError: true`) like any other handler error.

Use `mcp.ElicitationSupported(ctx)` to choose a different path up front, for
example a tool argument instead of a question.

## Federated remote servers

When this server proxies a remote MCP server (`RegisterRemoteServer`,
`RegisterRemoteServerDiscoverable`, the namespace and unprefixed
`execute_tool` fallbacks, a request-scoped `NewRemoteProvider`), a remote
tool, prompt or resource that asks for input reaches **your** caller, and the
answer goes back to the remote. Nothing needs configuring: the forwarding
`Client` runs with your handler's context and puts each question to your
caller with `Elicit`, so any mix of eras works on the two hops.

| Remote (upstream) | Your caller (downstream) | What happens |
| --- | --- | --- |
| 2025-x | 2025-x | The remote's `elicitation/create` is forwarded to your caller as an `elicitation/create` of yours; the answer is sent back to the remote. |
| 2025-x | 2026-07-28 | The question goes into your `InputRequiredResult` and the forwarded call is cancelled. On your caller's retry the remote is called again and, when it asks the same question, gets the answer from your caller's `inputResponses`. |
| 2026-07-28 | 2025-x | Each of the remote's `elicitation/create` input requests is put to your caller; the remote is retried with `inputResponses` and its exact `requestState`, round after round, until it completes. |
| 2026-07-28 | 2026-07-28 | The remote's questions go into your `InputRequiredResult`. The remote's `requestState` and open questions travel inside **your** signed `requestState`, so your caller's retry resumes the remote's exchange instead of starting it over. |

Details:

- **Capabilities.** A Legacy (2025-x) connection declares form-mode
  elicitation in `initialize`, once for every caller. `RegisterRemoteServer`
  and `NewRemoteProvider` mark their `Client` as forwarding before its first
  request, so pass `RegisterRemoteServer` a `Client` you haven't initialized
  yourself: one initialized earlier has already told a Legacy remote it can't
  be asked. (A `Client` that neither forwards nor has an `OnElicitation`
  handler doesn't declare elicitation at all.) A Modern (2026-07-28)
  request declares it only when the caller it is forwarded for can be asked
  (`ElicitationSupported`); sampling and roots are never declared.
- **One connection, many callers.** A `Client` is shared by every caller, so
  each `elicitation/create` is answered for the forwarded call it belongs to:
  on HTTP, the call whose response stream carried it; on stdio, the call
  named by the request's `io.github.paularlott/relatedRequestId` `_meta`
  hint (this library's servers send it), or else the only call in flight.
  Concurrent callers never get each other's questions.
- **A caller that cannot be asked.** When the call cannot be identified, or
  its caller cannot be asked (no elicitation capability, no SSE stream), a
  2025-x remote is answered `{"action": "cancel"}` at once: no user made a
  choice, and the remote never waits. A 2026-07-28 remote is not told the
  client can elicit; if it asks anyway, the call fails with
  `ErrInputRequired`.
- **Repeated work.** With a 2025-x remote and a 2026-07-28 caller the remote
  is called again on each of your caller's rounds, so it repeats its work up
  to the question, as any 2025-x server must allow a client to.
- **Keys.** Relayed questions get keys like `relay-1.0.name` (the federated
  call's position in your handler, the remote's round, the remote's key) or
  `relay-1.legacy.1` for a 2025-x remote, deterministic across re-runs.
- **Sampling and roots** input requests from a remote are not relayed: a
  2025-x remote's `sampling/createMessage` or `roots/list` is answered with
  Method not found, and a 2026-07-28 remote asking for either fails the call
  with `ErrInputRequired`.

## Asking an application that calls tools in-process

An application that runs tools itself through `CallTool` (a chat UI running
the model's tool calls, say) has no client to ask. `CallToolWithInput` lets it
be asked as a 2026-07-28 client is: when the tool calls `Elicit`, the call
ends with an `InputRequired` instead of a result, and the application asks
its user and calls again with the answers.

```go
resp, need, err := server.CallToolWithInput(ctx, name, args, nil)
for err == nil && need != nil {
    answers := map[string]*mcp.ElicitResult{}
    for key, q := range need.Requests {
        answers[key] = askUser(q.Message, q.Schema) // accept, decline or cancel
    }
    resp, need, err = server.CallToolWithInput(ctx, name, args,
        &mcp.ToolInput{Responses: answers, State: need.State})
}
```

The tool runs again from the top on each call, as on 2026-07-28 (use
`Remember` for work worth keeping). A federated remote's questions arrive
the same way, whichever era the remote speaks. As a client would, answer
with complete values; properties an accepted answer leaves out that have a
default are filled with it.

`State` is bound to the tool name and arguments, to in-process calls (an MCP
client's `tools/call` refuses it, and `CallToolWithInput` refuses an MCP
client's), and to the user; it expires after `SetRequestStateTTL`. Answers
or a `State` that fail a check are an error wrapping
`ErrInvalidElicitationResult`. The state round-trips through the
application, so it may hold it anywhere, a browser included, but only the
user it belongs to should get it.

**Name the user.** The user is ctx's `TokenInfo` Subject (`WithTokenInfo`),
or, for an application with its own logins, the one given with
`WithInputPrincipal(ctx, userID)`. With neither, the state is bound to no
user and anyone holding it can answer with it, so a multi-user application
must set one. Plain `CallTool` is unchanged: a tool it runs cannot ask.

### Answering while the call waits

An application that can ask its user while the call is still running (a
server-side tool loop streaming to a browser, say) can answer directly
instead: attach an `ElicitationHandler` to the call's context.

```go
ctx = mcp.WithElicitationHandler(ctx, func(ctx context.Context, req mcp.ElicitationRequest) (*mcp.ElicitResult, error) {
    return askInBrowser(ctx, req.Message, req.Schema) // waits for the user
})
resp, err := server.CallTool(ctx, name, args)
```

`Elicit` calls the handler and waits, so the tool runs once; federated
remotes' questions arrive the same way, and `ElicitationSupported` is true.
Defaults fill properties the answer leaves out, the answer is checked
against the schema, and an error from the handler (`ErrElicitationTimeout`,
say) is returned from `Elicit`. The handler's context ends after
`DefaultElicitationTimeout` when the call's own has no deadline, and the
handler must return when it does. Inside a request from an MCP client, the
client is asked, never the handler. A remote server's question that can't be
tied to a call is answered `cancel` rather than put to the handler's user.

## Answering elicitation in a Client

An application that uses this library's `Client` can answer a server's
questions itself, a CLI prompt or a UI dialog for example, with
`OnElicitation`:

```go
client := mcp.NewClient(url, nil, "")
client.OnElicitation(func(ctx context.Context, req mcp.ElicitationRequest) (*mcp.ElicitResult, error) {
    // Show req.Message and a form built from req.Schema to the user.
    answers, ok := askUser(req.Message, req.Schema)
    if !ok {
        return &mcp.ElicitResult{Action: mcp.ElicitDecline}, nil
    }
    return &mcp.ElicitResult{Action: mcp.ElicitAccept, Content: answers}, nil
})
if err := client.Initialize(ctx); err != nil { ... }
```

Register the handler before `Initialize`. With it, the Client declares
form-mode elicitation, and:

- **2025-06-18 / 2025-11-25:** the server's `elicitation/create` request is
  answered by the handler. A server may send it on the call's response stream
  or on the session's GET event stream, so over HTTP the Client also opens the
  GET stream (as `EnableNotifications` does); release it with `Close`.
- **2026-07-28:** when a call returns an `InputRequiredResult` with
  elicitation input requests, the handler answers each one and the Client
  retries the call with the answers and the server's exact `requestState`,
  under a new request id, until the server completes. A result without
  `resultType` is complete, and one call's state is never sent with another.
- On accept, any schema property the handler leaves out that has a `default`
  is filled with it, as the spec asks clients that support defaults to do
  (SEP-1034).
- A handler that returns an error, or an unknown action, answers cancel.

Without a handler, questions are cancelled on 2025-x, and on 2026-07-28 the
Client doesn't declare elicitation, so the server can't ask. A Client that a
Server uses to forward calls relays questions to the Server's own caller when
that caller can be asked (see above), and uses the handler otherwise.

## Not implemented

- **URL mode** (`mode: "url"`, the `-32042` URLElicitationRequiredError and
  `notifications/elicitation/complete`). It exists only in 2025-11-25 and
  2026-07-28 forbids it; a client that declared only URL mode is treated as
  not supporting elicitation, and a remote's URL-mode request is refused.
- **Sampling and roots**, the other server-to-client requests, are
  deliberately not implemented in either era: 2026-07-28 deprecates them
  (SEP-2577).
