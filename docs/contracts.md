# Contracts

The Go definitions are authoritative:

- `internal/protocol`: browser messages and `Connection`.
- `internal/provider`: `Recognizer`, `Synthesizer` and `Responder`.
- `internal/server`: `SessionFunc`, which runs one session over a `Connection`.

## Session

The browser opens a WebSocket at `/session`. One connection is one session:
starting opens it and stopping closes it. A second connection is closed with code
1013 while a session is active. There is no reconnection or resumption.

The server sends `session.ready` when input may be sent. The browser streams no
microphone audio before that. Typed input works without a microphone.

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
| `reply.end` | `turn` | No more text for this turn, whether it succeeded or failed. |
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

## Cancellation and errors

- `Synthesize` is cancelled through its context when its audio becomes obsolete.
- `Respond` is not cancelled by an interruption, because the agent may be running
  tools. Cancel it only when the session ends. Never repeat a submission.
- Submissions reach the agent in order. The next one is sent once the previous
  `Respond` has called `accepted` (for Stavrobot, on response headers) or
  returned; it does not wait for generation to finish. A responder must bound
  that wait (Stavrobot: 30 seconds for headers) without limiting a running
  reply.
- At most 32 phrases wait to be spoken. A reply that overflows is spoken up to
  that point, an `error` says so, and its full text is still delivered.
- After a `recognizer` error the browser releases the microphone. Typing works.
- Errors from adapters are logged, so they must not quote the provider's text.
- When the session context ends or `Receive` fails, close the recognition stream,
  stop all work and return.
- `Failure.message` is written by the server for the user. Do not forward raw
  provider errors, and never log credentials or audio.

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
