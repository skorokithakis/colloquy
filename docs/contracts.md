# Contracts

The Go definitions are authoritative:

- `internal/protocol`: browser messages and `Connection`.
- `internal/provider`: `Recognizer`, `Synthesizer`, `Responder` and, for
  steering, `SteeringResponder` and `Steering`.
- `internal/server`: `SessionFunc`, which runs one session over a `Connection`.

## Session

The browser opens a WebSocket at `/session`. One connection is one session:
starting opens it and stopping closes it. A second connection is closed with code
1013 while a session is active. There is no reconnection or resumption.

The server sends `session.ready` when input may be sent. The browser streams no
microphone audio before that. Typed input works without a microphone. Stopping
closes the session and discards held speech and queued assistant requests.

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
| `input.cancel` | `turn` | Cancel the work behind the turn last named by `cancel.available`. Sent by the Cancel button or an exact typed `/stop`, never by speech. |
| `speech.started` | | Local detection fired; playback is already paused. |
| `speech.ended` | | Local detection went quiet. Not a turn boundary. |
| `playback.progress` | `segment`, `playedMilliseconds`, `finished` | Send when a segment starts, periodically, and when it finishes. |

### Server to browser

| Type | Data | Meaning |
|---|---|---|
| `session.ready` | | Session accepted. |
| `transcript` | `stable`, `provisional` | The whole current utterance; replaces the last one. |
| `turn.submitted` | `turn`, `text`, `source` (`speech` or `typed`) | Transcript boundary: clear the live transcript if `source` is `speech`. |
| `reply.delta` | `turn`, `text` | Public assistant text to append. |
| `reply.end` | `turn` | No more text for this turn, whether it succeeded, failed, was cancelled or was superseded by a steered correction. |
| `cancel.available` | `turn` | The turn that can be cancelled now. Zero revokes it. |
| `segment.start` | `turn`, `segment`, `text` | Audio for this segment follows. |
| `segment.end` | `segment` | All audio for this segment was sent. |
| `playback.resume` | | Answers one `speech.started`. |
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
never ends a pause: it may be unrelated to the speech that caused one.

The server holds back further synthesis until earlier segments are reported
`finished`, so every segment that got `segment.end` and was not cancelled must
eventually be reported. A segment whose synthesis failed also gets `segment.end`;
its partial audio plays out.

## Interruption

1. The browser detects speech, pauses at once and sends `speech.started`.
2. The controller decides whether it was speech. Recognized words confirm it,
   and it sends `playback.cancel` if any audio is unplayed.
3. The server sends exactly one `playback.resume` for every `speech.started`,
   even when nothing was playing. For confirmed speech it waits for
   `speech.ended`, so replies to typed input stay paused while the user talks.
   A turn boundary releases a pause only when local detection is quiet, because
   it may belong to earlier speech. Words that trail `speech.ended` release it
   at once.
   With no words it follows after a short wait. Typed input never ends a pause.
4. The browser continues only when it has a `playback.resume` for each
   `speech.started` it sent, so an answer to an earlier detection cannot resume
   audio over later speech.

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

## Cancellation and errors

- `Synthesize` is cancelled through its context when its audio becomes obsolete.
- `Respond` is not cancelled by an interruption, because the agent may be running
  tools. Cancel it only when the session ends or an explicit cancellation
  succeeds. Never repeat a submission.
- Without steering, only one `Respond` is active per session, in demo mode as well as with
  Stavrobot. Later submissions stay in a local ordered queue until the active
  `Respond` returns, whether it completed or failed. The queue has no fixed length
  or timeout; a reply that keeps streaming holds later requests until it ends or
  the session stops. Interruption stops audio and mutes queued replies too, while
  their reply text still arrives. Stopping the session drops queued requests; a
  request already sent may still have been acted on. A responder must bound its
  wait for response headers (Stavrobot: 30 seconds) without limiting a running
  reply.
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

Off unless the responder returns a `Steering` session, which the Stavrobot client
does with `STAVROBOT_STEER=true`. Demo mode never does.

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
- A response header `X-Stavrobot-Stop: true` says the stream can be cancelled. The
  control request has the message `/stop`, the steer header and
  `X-Stavrobot-Stop: <id>`. It answers `stopped` or `stop_ignored` and is bounded
  to 10 seconds. `stopped` can also arrive on the affected streams first, and is
  authoritative whenever it arrives. No control request is sent for a stream that
  did not offer it.
- If a correction stream ends after its first chunk before an acknowledgement,
  its reply is retained while an earlier stream could still send
  `steering_applied` for it. If all earlier streams end without that marker, the
  reply fails.

Cancellation in the controller:

- The target is the oldest running stream that offers it. A correction that is
  not yet confirmed is never the target.
- While the control request is pending, new input is accepted and held back.
  Held speech from before the request is detached from speech finalized later,
  so later speech stays separate and is kept.
- On success the target's work and corrections confirmed as steered into it stop,
  queued messages and held speech from before the request are discarded, and
  audio owned by the cancelled turns is cancelled. Ordinary streams that have not
  been confirmed as steered stay open until the backend sends them `stopped` or
  they finish; audio owned by other turns and the microphone carry on.
- On `stop_ignored`, a stale target or a failure, the browser gets an `error`,
  nothing is discarded and held-back or restored input is sent.

## Ownership

| Work | Owns |
|---|---|
| Browser client | `web/static/` |
| Soniox adapters | `internal/soniox/` |
| Stavrobot client | `internal/stavrobot/` |
| Demo responder | `internal/demo/` |
| Turn controller | `internal/session/` |
| Integration | `main.go`, `README.md` |

Settings already exist in `internal/config`. The content security policy is
`default-src 'self'`, so the client cannot use inline scripts or styles. A change
to a contract affects all of the above and belongs in this document.
