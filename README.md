# Colloquy

[![Vibe-coded: 7 out of 11](https://skorokithakis.github.io/viberater/meter/7.svg)](https://skorokithakis.github.io/viberater/)

A single-user voice conversation with Stavrobot in the browser. The server holds
all provider credentials; the browser only talks to the server.

## Setup

Go 1.24 or later is the only tool needed to build. To run you also need a Soniox
API key and, except in [demo mode](#demo-mode), a reachable Stavrobot with its
API key.

Set the variables below in the server's environment, from a secret store or a
file only you can read. Keep keys out of the repository, the command line and the
browser. Then:

    go build
    ./colloquy

Open the address it logs. The page is embedded in the executable.

## Demo mode

`./colloquy --demo` replaces only the assistant with a local responder. Soniox is
still real, so audio and text go there as usual. The `STAVROBOT_*` variables are
ignored.

The reply depends on what you say or type, in Greek if the message is mainly
Greek and in English otherwise:

| Message | Reply |
|---|---|
| Contains the word `story` or `ιστορία` | A story of over a minute when spoken, streamed for about 45 seconds. |
| Contains the word `fail` or `αποτυχία` | Some text, then an error. |
| Anything else | The message repeated back. |

Case and punctuation do not matter. Replies arrive one word every 150 ms.

Demo mode has no [steering](#steering).

Assistant requests are serialized in demo mode. A message typed or spoken
while a reply streams waits until that reply finishes, then runs in order.
Interrupting stops the audio at once, and the interrupted reply's text keeps
arriving while the later message waits.

## Configuration

All settings are environment variables, read by the server only. The server does
not start without the required ones.

| Variable | Meaning |
|---|---|
| `SONIOX_API_KEY` | Required. Key for a Soniox project in the region set by `SONIOX_REGION`. |
| `SONIOX_VOICE` | Required. A Soniox voice name or cloned voice identifier. |
| `SONIOX_REGION` | Optional. [Region](https://soniox.com/docs/data-residency) of the Soniox project: `eu`, `jp` or `in`. Empty means US. |
| `SONIOX_SPEED` | Optional. Speaking rate from `0.7` to `1.3`; `1.0` is normal. Empty means Soniox's default. Non-numeric or out-of-range values stop the server from starting. |
| `STAVROBOT_URL` | Required except in demo mode. Base URL of Stavrobot's OpenAI-compatible API, **including `/v1`**. Use HTTPS unless it is on the same machine. |
| `STAVROBOT_API_KEY` | Required except in demo mode. Stavrobot credential. |
| `STAVROBOT_MODEL` | Optional. Model name to request. |
| `COLLOQUY_ADDRESS` | Listen address. Default `127.0.0.1:8737`. |
| `COLLOQUY_ORIGIN` | The one origin browsers may use. Default `http://` plus the address. Required if the address is not loopback. |
| `COLLOQUY_TOKEN` | Required if the address is not loopback, optional on loopback. When set, 32 to 1024 visible ASCII characters without spaces; sessions authenticate even on loopback. |
| `COLLOQUY_TURN_GRACE_MS` | Optional. Whole number of milliseconds a finalized spoken turn waits for resumed speech before it is submitted. Default `800`. `0` disables the hold. Negative, non-numeric or overflowing values stop the server from starting. |

Requests must use the host in `COLLOQUY_ORIGIN`, so with the default you open
`http://127.0.0.1:8737`, not `localhost`. A `localhost` listen address is pinned
to the IPv4 loopback interface while still using `localhost` for the origin and
`Host` check. With `COLLOQUY_TOKEN` set, the page asks for the token and keeps
it in an HttpOnly, SameSite=Strict cookie that is Secure on HTTPS; a wrong token
shows an alert reading "Incorrect token." A client can instead send
`Authorization: Bearer <token>`. Changing the token invalidates existing
cookies. On loopback without a token, there is no login, but requests still need
the exact origin. The token is never put in URLs or logs. To use another
machine, set `COLLOQUY_TOKEN`, put an authenticating TLS proxy in front that
keeps the `Host` header, and set `COLLOQUY_ORIGIN` to its `https://` origin.
Browsers only allow the microphone on HTTPS or loopback.

## Deployment

`Dockerfile` builds a static binary and runs it as a non-root user on Alpine
with CA certificates. `compose.yaml` builds one service on the default bridge
network, publishes it on `127.0.0.1:8737` by default and restarts it unless
stopped. It mounts no volumes and sets `COLLOQUY_ADDRESS` to `0.0.0.0:8737`
inside the container. Publish on another host address with
`COLLOQUY_PUBLISH_ADDRESS`, for example `COLLOQUY_PUBLISH_ADDRESS=0.0.0.0`.
The remaining settings, including the token, origin, providers and turn grace,
come from the Compose environment, so a deployment needs at least:

    COLLOQUY_TOKEN=<generated token>
    COLLOQUY_ORIGIN=https://colloquy.example.com
    SONIOX_API_KEY=<key>
    SONIOX_VOICE=<voice>
    STAVROBOT_URL=https://stavrobot.example.com/v1
    STAVROBOT_API_KEY=<key>

Generate a token with `openssl rand -hex 32`; any 32 to 1024 visible ASCII
characters without spaces work. `COLLOQUY_ORIGIN` must be the public HTTPS
origin browsers use. `SONIOX_REGION`, `SONIOX_SPEED`, `STAVROBOT_MODEL` and
`COLLOQUY_TURN_GRACE_MS` are optional. The server refuses to start without the
required settings, including `COLLOQUY_TOKEN`. Build and start it with
`docker compose up -d --build`.

For [Harbormaster](https://harbormaster.readthedocs.io/), put the settings in a
file next to `harbormaster.yml`, outside the app repository, and point the app
at it:

    apps:
      colloquy:
        url: https://github.com/example/colloquy.git
        branch: main
        environment_file: secrets/colloquy.env

`secrets/colloquy.env` is plain `KEY=value` lines with no comments, and the
path is relative to the Harbormaster config file. Keep it out of version
control and readable only by the owner. `compose.yaml` is found automatically in
the repository root and needs no Harbormaster-managed volumes.

Terminate HTTPS with a proxy that keeps the `Host` header and forwards
WebSockets. For example, with [Caddy](https://caddyserver.com/):

    colloquy.example.com {
        reverse_proxy 127.0.0.1:8737
    }

Caddy keeps the incoming `Host` and proxies WebSockets, so setting
`COLLOQUY_ORIGIN=https://colloquy.example.com` lets the browser log in and use
the microphone over HTTPS.

## Steering

With Stavrobot, steering is always on and a correction reaches Stavrobot while
it's still working on your last message. It needs a Stavrobot whose
OpenAI-compatible API supports steering. Demo mode has no steering.

Type or say the correction as usual. Colloquy sends it as soon as Stavrobot has
started answering the message before it, without waiting for the reply to end.
Then one of two things happens:

- Stavrobot works it into the reply in progress. The old reply ends where it is,
  and the updated answer appears under your correction. You can send several.
- It arrives too late for that, and gets a reply of its own. Both replies stay.

Colloquy only follows a correction from one of its own requests to another. If
Stavrobot reports a merge with anything else, that reply fails.

Typing `/stop` sends an ordinary message. There's no Cancel button or command,
and Colloquy never asks Stavrobot to stop work. Pressing Stop ends the session,
stops listening for replies and drops queued messages and held speech. The active
request is cancelled from this side, but whatever Stavrobot is doing may carry
on.

A reply can take as long as its tools need. There's no timeout once Stavrobot
has sent response headers, which it has 30 seconds to do. A failed request is
reported and never sent again.

## Microphone

The browser asks for microphone permission after you press Start. If you refuse,
have no device or lose it, the page says so and typing still works. To try again,
allow the microphone in the browser's site settings, then press Stop and Start.
Stop releases the device.

Use headphones: there is no echo cancellation requirement, so speakers can make
the assistant interrupt itself.

"Microphone off" means no audio leaves the browser. A recognition stream that was
already open stays connected, kept alive by pings, until you press Stop. If the
microphone goes away in the middle of a sentence, that sentence may never be
submitted. If speech recognition fails, held finalized speech is submitted
before the error clears the transcript, and typing still works.

## Where your data goes

| Data | Sent to |
|---|---|
| Microphone audio, continuously while the microphone is on, silence included | Soniox speech-to-text, in your project's region |
| Text of each spoken phrase of a reply | Soniox text-to-speech, in your project's region |
| Typed messages and finished spoken turns | Your Stavrobot, and whatever model and tool providers it uses (nowhere in demo mode) |

Colloquy stores no audio or conversation. Server logs record that a provider
failed, with a status number where there is one, but none of the provider's text.
The browser only gets a generic message. Retention at Soniox and behind Stavrobot
is governed by their settings and terms.

## Limitations

The first two apply only in demo mode, which has no [steering](#steering):

- Messages are sent in order, one assistant request at a time. The next message
  waits locally until the previous request has finished or failed. A reply that
  keeps streaming holds later messages until it ends or you press Stop.
- A correction does not steer work in progress. Interrupting stops speech only,
  so the earlier reply's text keeps arriving and the correction waits in the queue
  until the earlier request finishes or fails.

These apply in both modes:

- Messages Stavrobot produces outside a request, such as reminders, never reach
  Colloquy.
- Some status and error messages arrive as ordinary reply text, so they are shown
  and spoken as if the assistant said them.
- A failed or disconnected request may still have been acted on. It is not sent
  again.
- Pressing Stop ends the session and cancels the active assistant request from
  this side. Queued messages and held spoken text are dropped.

And in speech:

- A very long reply is read aloud only in part. All of it is shown.
- Recognition is hinted for English and Greek.
- The turn grace starts when speech recognition reports an endpoint, after your
  voice stops, and defaults to 800 ms. Each further endpoint restarts the hold.
  Speech resumed during the hold prevents submission and merges into the same
  turn when recognition catches up. A pause longer than the grace can still end
  your turn, especially after words that make a whole sentence. A later turn
  stops the speech of the reply to the earlier one.
- Finalized spoken text stays visible in the transcript while it waits out the
  grace. Typed input submits any held finalized speech first, then the typed
  message. Recognition failure submits held finalized speech before the error
  clears the transcript.
- Each spoken phrase is synthesized in one language, chosen by whether Greek or
  Latin letters prevail. Words in the other language may be mispronounced, as
  may Greek written in Latin letters.
- Detected sound lowers reply audio instead of pausing it. If detected sound
  continues for 5 seconds with no recognized words, the audio returns to full
  volume.

## Development

    go vet ./...
    go test -race ./...

The Go tests use local substitutes for Soniox and Stavrobot, plus fake providers
for the session controller. They cover steering with settings from the
environment, long-running tools, several corrections in either reporting order,
late corrections, lost acknowledgements, interruptions, turn grace, disconnects
and cleanup, and the serialized queue in demo mode. They also cover failure
recovery, dropping queued requests and held speech on stop, delayed recognition,
noise, withdrawn continuations, recognition failure, zero grace, duplicate
endpoints and config parsing. They also cover token startup rules, bearer and
cookie authentication, login, origin checks, one session and token rotation.
They check that every Stavrobot request sends the steering header and that
`/stop` goes to Stavrobot as ordinary text. They do not run the page's
JavaScript, and none of them talks to a real Stavrobot. The shared contracts are
in [docs/contracts.md](docs/contracts.md).

`checks/tools.py` drives the page in Chromium against a test-only server harness
that runs the real demo server and login with local fake speech services and a
synthetic microphone. It checks browser tool exchange, login, both tool
commands, ordinary typed conversation, an interleaved-turn UI case, and that
only assistant echoes are synthesized, without contacting Soniox, Stavrobot or a
live microphone. It needs Go and Chromium, installed as below, and writes to
`checks/output`:

    checks/tools.py

## Live checks

`checks/browser.py` builds and starts the server in demo mode and drives the page
in Chromium, with synthetic speech as the microphone and real Soniox. Every run
is billed. It needs [uv](https://docs.astral.sh/uv/), Go, and `SONIOX_API_KEY`,
`SONIOX_VOICE` (not `Daniel`, which is the simulated speaker) and
`SONIOX_REGION` (may be empty) in the environment. Install the browser once:

    uv run --with playwright==1.59.0 playwright install chromium

Then run all scenarios, some by name, or list them:

    checks/browser.py
    checks/browser.py english noise
    checks/browser.py --list

It covers typed turns, including `/stop` sent as ordinary text; spoken English,
Greek and mixed turns; a short pause inside a sentence; an unfinished sentence;
two spoken fragments with a 0.7 s pause merged into one turn; interrupting a long
reply and waiting for the queued correction after the interrupted reply's text
ends; short noise during a reply; a failing assistant; a rejected Soniox key;
Stop during a reply; starting again after Stop; release of the microphone and
audio; the timing panel; console errors and content security policy violations.
It doesn't exercise steering, because the demo assistant doesn't support it.
Every scenario runs in demo mode against real Soniox with synthetic speech from a
fake microphone, and no real assistant is contacted. It prints the delays it
measured and leaves screenshots for desktop, tablet and phone widths, trace JSON
and server logs in `checks/output`.

Measured delays use the synthetic microphone tap and the page's audio output
clock. The local speech detector can fire about 300 ms early at the quiet end of a
sentence, so the panel check allows 150 ms early and 400 ms late. Playback timing
uses the median delivery delay of the page's audio output, and the interruption
and noise checks watch the playback gain lower and return to full volume.
Synthetic speech and Soniox recognition vary between runs, so checks use
tolerance thresholds and a transcript word recall of at least 0.8. The checks
do not exercise a real microphone, speaker echo, other browsers, a real
microphone permission refusal or a real Stavrobot.

A person still has to check, with real keys:

1. Speak to it through a real microphone and headset, in a room with ordinary
   noise. Pause mid-sentence to try the turn grace, and cough and tap the
   microphone during a reply.
2. Judge how the voice sounds and pronounces English, Greek and a mixture.
3. Refuse the microphone permission, and separately unplug the headset during a
   session. Typing still works.
4. Repeat in each other browser you use, watching its console.
5. Play replies through speakers, to see whether the echo makes the assistant
   interrupt itself.
6. Check that the browser's recording indicator turns off after Stop.
7. Against a real Stavrobot: correct a reply while a slow tool runs, type
   `/stop` as an ordinary message, wait until Stavrobot has received it, then
   press Stop. The correction changes the reply in progress, `/stop` is sent as
   ordinary text, and Stop ends the local session without asking Stavrobot to
   cancel the tool.

## Client tools

Before any input, the page declares three client tools that run in the browser:
`get_current_time`, which returns the local date, time and time zone,
`get_window_size`, which returns the viewport width and height in pixels, and
`hang_up`, which ends the call after the reply containing it has been spoken.
The server forwards those declarations with every request to Stavrobot. When the
assistant calls one, the call appears on the page before the reply ends as a
compact Tool entry, and the page runs it and returns the result; the assistant
then continues in a new turn with the result. `hang_up` is the exception: the
page returns no result, so the assistant does not continue. Only the assistant's reply is
spoken, and a tool call or result does not add a duplicate user message. Text
alongside a tool call is still shown and spoken as usual. The server never runs
browser tools or waits for their results, and replies end normally if no result
arrives. Invalid, incomplete, duplicate or stale results are rejected with a
session error and do not send a turn.

In demo mode, type `tool get_current_time`, `tool get_window_size` or
`tool hang_up` to simulate a call to a declared tool with no arguments. The next
reply echoes the result from the browser. `tool hang_up` sends no result and
stops the session instead. A tool that was not declared is never called; the
message is just echoed like any other.
