# Contracts

The Go definitions are authoritative:

- `internal/protocol`: browser messages and `Connection`.
- `internal/provider`: `Recognizer`, `Synthesizer`, `Responder` and, for
  steering, `SteeringResponder` and `Steering`. Tool-capable responders also
  implement `RequestResponder` and `RequestSteering`. A `Synthesizer` may also
  implement `PreparingSynthesizer`, whose `Prepare` returns a one-use
  `PreparedSynthesizer`.
- `internal/server`: `SessionFunc`, which runs one session over a `Connection`.

## Authentication

`COLLOQUY_TOKEN` is required when `COLLOQUY_ADDRESS` is not loopback, optional
on loopback, and when set must be 32 to 1024 visible ASCII characters without
spaces (`!` through `~`), so both a form and a bearer header can submit it. When
set, sessions authenticate even on loopback. Every request must use the host in
`COLLOQUY_ORIGIN`, as before. A `localhost` listen address is pinned to the IPv4
loopback interface while `COLLOQUY_ORIGIN` keeps its `localhost` host.

`GET /` serves the browser page when the token is unset or the request carries
a valid cookie or bearer token. Otherwise it serves the token form. `POST
/login` requires the exact `Origin` and a form field `token`. On success it sets
the `colloquy_session` cookie, derived from the token with HMAC-SHA-256, with
`HttpOnly`, `SameSite=Strict`, `Path=/`, and `Secure` when `COLLOQUY_ORIGIN` is
HTTPS, then redirects to `/`. A wrong token shows the form again with status
401 and an accessible alert reading "Incorrect token." Rotating the token
invalidates existing cookies. There is no logout or rate limiting. The token is
never placed in a URL, log, or repository.

`GET /session` decisions happen before the WebSocket upgrade:

- Any present `Origin` must equal `COLLOQUY_ORIGIN`, including with a bearer.
- A valid `Authorization: Bearer <token>` is accepted without `Origin`. An
  invalid or malformed present `Authorization` is rejected with 401.
- With no bearer, a valid cookie needs the exact `Origin`.
- With no token configured, loopback sessions also need the exact `Origin`.
- Mismatched origins are rejected with 403 before the upgrade. Only an
  authenticated request can take the single session slot.

Comparisons of tokens and cookies are constant time.

## Session

The authenticated browser opens a WebSocket at `/session`. One connection is one session:
starting opens it and stopping closes it. A second connection is closed with code
1013 while a session is active. There is no reconnection or resumption.

The server sends `session.ready` when input may be sent. The browser streams no
microphone audio before that. Typed input works without a microphone and is
always ordinary text, including `/stop`. Stopping closes the session and discards
held speech and queued assistant requests.

## Frames

Text frames are JSON: `{"type": "...", "data": {...}}`. `data` may be omitted
from client messages that have no fields.

Binary frames are mono signed 16-bit little-endian PCM:

- Browser to server: microphone samples at 16000 Hz, no header, at most 64 KiB.
  Send small chunks (about 20 to 100 ms), continuously while the microphone is
  on, including silence, so that the recognizer can find the end of a turn.
- Server to browser: a 4-byte big-endian segment identifier, then samples at
  24000 Hz.

### Browser to server

| Type | Data | Meaning |
|---|---|---|
| `input.text` | `text` | A typed message. |
| `speech.started` | | Local detection fired; playback is already ducked (lowered). |
| `speech.ended` | | Local detection went quiet. Not a turn boundary. |
| `playback.progress` | `segment`, `playedMilliseconds`, `finished` | Send when a segment starts, periodically, and when it finishes. |
| `tools.declare` | `tools` | One optional list of OpenAI function tools, before any other input. |
| `tool.results` | `results` | One batch of `{id, content}` results matching pending calls. |

### Server to browser

| Type | Data | Meaning |
|---|---|---|
| `session.ready` | | Session accepted. |
| `transcript` | `stable`, `provisional` | The whole current utterance; replaces the last one. |
| `turn.submitted` | `turn`, `text`, `source` (`speech`, `typed` or `tool`) | Transcript boundary: clear the live transcript if `source` is `speech`. A `tool` turn has empty `text`. |
| `reply.delta` | `turn`, `text` | Public assistant text to append. |
| `tool.calls` | `turn`, `calls` | Tool calls `{id, name, arguments}` for the turn, with `arguments` a JSON string. Always before `reply.end`. |
| `reply.end` | `turn` | No more text or tool calls for this turn, whether it succeeded, failed or was superseded by a steered correction. |
| `reply.spoken` | `turn` | All audio for this turn has finished or was discarded. Sent once per turn, after its `reply.end`. |
| `segment.start` | `turn`, `segment`, `text` | Audio for this segment follows. |
| `segment.end` | `segment` | All audio for this segment was sent. |
| `playback.resume` | | Answers one `speech.started`, ending the duck it caused. |
| `playback.cancel` | `throughSegment` | Discard all segments up to and including this one. |
| `error` | `component`, `message` | `recognizer`, `synthesizer`, `responder` or `session`. |

## Identifiers and playback

`turn` and `segment` are separate counters, starting at 1 and increasing for the
life of the connection. They are never reused.

The server sends segments in playback order, one at a time: `segment.start`, its
audio, then `segment.end`. The browser plays them in that order. After
`playback.cancel` it drops any later frame or message for a cancelled segment. A
cancelled segment may never get `segment.end`. `throughSegment` is 0 when no
segment has been sent.

`playback.cancel` affects audio only. Reply text keeps arriving for the turn. It
never ends a duck: it may be unrelated to the speech that caused one.

The server holds back further synthesis until earlier segments are reported
`finished`, so every segment that got `segment.end` and was not cancelled must
eventually be reported. A segment whose synthesis failed also gets `segment.end`;
its partial audio plays out.

The server sends `reply.spoken` once per turn, after that turn's `reply.end`,
when no phrase for the turn is queued or being synthesized and every segment of
the turn was reported `finished` or discarded by `playback.cancel`. A turn that
never produced audio gets it as soon as it ends. Ducked playback continues, so a
duck does not delay it; only the remaining segments must finish or be discarded.

## Synthesis preparation

When a turn is submitted, the controller calls `Prepare` once if it holds no
prepared synthesizer, which starts opening one connection in the background for
that session. The next phrase synthesized spends it, waiting if its connection
is still opening rather than opening another. A phrase left over from an earlier
reply may take it. At most one prepared connection exists per session, and all
other phrases open one connection each as usual.

If opening the prepared connection fails, or it has expired, the phrase opens
its own connection the normal way without retrying. The prepared connection
belongs to the session, not to the shared synthesizer. An unused connection is
closed after 30 seconds, before Soniox's 40-second idle timeout, with no
keepalive, and the session calls `Close` when it ends. `Close` does not wait for
an opening handshake to finish: it marks the connection discarded and cancels
the opening, and the opening attempt closes any socket it obtains afterwards.
When a phrase uses the prepared connection, the adapter logs the reuse together
with how long opening took and how long the phrase waited for it, instead of an
opening time for that phrase.

## Interruption

1. The browser detects speech, ducks playback at once and sends `speech.started`.
2. The controller decides whether it was speech. Recognized words confirm it,
   and it sends `playback.cancel` if any audio is unplayed.
3. The server sends exactly one `playback.resume` for every `speech.started`,
   even when nothing was playing. For confirmed speech it waits for
   `speech.ended`, so replies to typed input stay ducked while the user talks.
   A turn boundary releases a duck only when local detection is quiet, because
   it may belong to earlier speech. Words that trail `speech.ended` release it
   at once.
   With no words it follows after a short wait. Typed input never ends a duck.
4. The browser returns to full volume only when it has a `playback.resume` for
   each `speech.started` it sent, so an answer to an earlier detection cannot
   restore full volume during later speech.

A turn is submitted only for typed input or a recognizer `EndOfTurn` with
nonempty text. Stable text alone is not a finished turn.

A finalized spoken turn is held for the configured turn grace: default 800 ms,
zero disables the hold, and negative, non-numeric or overflowing
`COLLOQUY_TURN_GRACE_MS` values stop the server from starting. The hold starts
when the recognizer reports the endpoint, after audio stops, and the held text
stays visible in `transcript`. Each further endpoint merges its text into the
same turn and restarts the hold; a repeated identical endpoint with no new speech
is ignored. Local speech detected during the hold marks a continuation and
prevents submission. Multiple local restarts are tracked separately from
recognized partial text, so each endpoint or withdrawn partial resolves only its
own continuation and a later restart stays active through a merge. Local speech
that restarts before the first endpoint also marks a continuation, so that
endpoint is held until the continuation resolves; an ordinary first utterance
whose local speech has only gone quiet still takes the normal grace. When
recognition catches up, the continuation joins the held turn and its endpoint
restarts the hold, even if recognition arrives after the original grace. Grace
is measured from the endpoint. The timeout for possible continuation, the
speech limit while local speech continues or the quiet grace after it ends, runs
alongside the grace instead of after it. If no continuation is recognized, the
turn submits once both the endpoint grace and that timeout have expired, with no
extra grace after the timeout. Resolving an earlier continuation keeps the
latest local fallback deadline, and an already expired fallback resolves
remaining restarts so held speech submits instead of stranding. Withdrawn
partial text, an empty endpoint and a local false alarm cannot strand held text.
Playback resume timers never affect the hold while a continuation is active.

Typed input submits any held finalized speech as a speech turn first, then the
typed turn. A recognition failure also submits held finalized speech before
clearing the transcript and reporting the error. Ending the session discards
held speech.

## Stopping and errors

- `Synthesize` is cancelled through its context when its audio becomes obsolete.
- `Respond` is not cancelled by an interruption, because the agent may be running
  tools. Cancel it only when the session ends. Never repeat a submission.
- In demo mode, which has no steering, only one `Respond` is active per session.
  Later submissions stay in a local ordered queue until the active `Respond`
  returns, whether it completed or failed. The queue has no fixed length or
  timeout; a reply that keeps streaming holds later requests until it ends or the
  session stops. Interruption stops audio and mutes queued replies too, while
  their reply text still arrives. Stopping the session drops queued requests; a
  request already sent may still have been acted on.
- At most 32 phrases wait to be spoken. A reply that overflows is spoken up to
  that point, an `error` says so, and its full text is still delivered.
- After a `recognizer` error, held finalized speech is submitted, the transcript
  clears and the browser releases the microphone. Typing works.
- Errors from adapters are logged, so they must not quote the provider's text.
- When the session context ends or `Receive` fails, close the recognition stream,
  cancel the active `Respond` and synthesis, drop queued requests and held
  speech, stop all work and return.
- `Failure.message` is written by the server for the user. Do not forward raw
  provider errors, and never log credentials or audio.

## Steering

Always on with Stavrobot, whose client always returns a `Steering` session. Demo
mode never does.

Wire protocol with Stavrobot:

- Every completion request sends `X-Stavrobot-Steer: true`. The first chunk of a
  stream carries its completion `id`.
- The next submission is sent after the first chunk of the previous one. Streams
  stay open together.
- A correction that merges ends its own stream with
  `stavrobot: {event: "steered", into: <id>}`. It has no reply text.
- The original stream sends `stavrobot: {event: "steering_applied",
  request: <id>}` before the updated text, once per correction. Text after the
  marker belongs to that correction's turn. The two streams are independent, so
  the marker and the acknowledgement arrive in either order. Neither is spoken.
- A correction that is too late streams an ordinary reply.
- If a correction stream ends after its first chunk before an acknowledgement,
  its reply is retained while an earlier stream could still send
  `steering_applied` for it. If all earlier streams end without that marker, the
  reply fails.

Stavrobot has 30 seconds to send response headers, which bounds a stalled request
without limiting a running reply.

The controller follows `steering_applied` markers to route each stream's text to
the right turn. Colloquy never sends a stop control request, and `/stop` is
ordinary typed text. Interrupting stops speech and audio playback only, and Stop
ends the session.

## Client tools

After `session.ready` and before any other input, the browser may send one
`tools.declare` with `data.tools`, a list of OpenAI `type: "function"` tools.
Each function needs a non-empty unique name. The session definitions are sent
with every Stavrobot completion request, including ordinary turns and
continuations; a client that never declares tools sends no `tools` field. A
second declaration, a declaration after input, or an invalid declaration is
reported as a `session` error and registers no tools.

Streamed assistant text is shown and spoken normally. Streamed OpenAI
`tool_calls` are collected by index, with fragments of `arguments` joined into
the JSON string, and sent as one `tool.calls` message for the turn before
`reply.end`. A tool call batch ends the reply without waiting for results, and
the server never runs a tool, waits for results, reruns a request or requires
results for ending tools. Text alongside a tool call still streams and speaks.

The client owns execution. It sends one `tool.results` batch with one
`{id, content}` per pending call from a `tool.calls` message, once. The batch
must match the pending call ids exactly, with no missing, extra, duplicate or
already-answered ids. Any invalid or stale batch is reported as a `session`
error, leaves the pending calls intact and submits no turn. An accepted batch
removes that pending batch and submits one new turn with source `tool` and empty
text, in normal turn order, through the same steering and Stop handling as other
turns. Its Stavrobot request has the session tools and messages containing the
assistant `tool_calls` followed by one `role: "tool"` message per result
(`tool_call_id` and `content`).

In demo mode the command `tool <name>` calls the declared tool `<name>` with
`{}` if it was declared and otherwise behaves like an ordinary message. A
declared tool is never invoked implicitly. The continuation turn echoes the
result contents as the assistant reply.

## Ownership

| Work | Owns |
|---|---|
| Browser client | `web/static/` |
| Soniox adapters | `internal/soniox/` |
| Stavrobot client | `internal/stavrobot/` |
| Demo responder | `internal/demo/` |
| Turn controller and client tool relay | `internal/session/`, `internal/protocol`, `internal/provider` |
| Authentication | `internal/config`, `internal/server`, `web/static/login.html` |
| Integration | `main.go`, `README.md` |

Settings already exist in `internal/config`. The content security policy is
`default-src 'self'; form-action 'self'; frame-ancestors 'none'`, so the client
cannot use inline scripts or styles. A change
to a contract affects all of the above and belongs in this document.
