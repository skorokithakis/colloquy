# Colloquy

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

Demo mode has no [steering or Cancel](#steering-and-cancel).

Assistant requests are serialized in demo mode too. A message typed or spoken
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
| `STAVROBOT_URL` | Required except in demo mode. Base URL of Stavrobot's OpenAI-compatible API, **including `/v1`**. Use HTTPS unless it is on the same machine. |
| `STAVROBOT_API_KEY` | Required except in demo mode. Stavrobot credential. |
| `STAVROBOT_MODEL` | Optional. Model name to request. |
| `STAVROBOT_STEER` | Optional. `true` turns on [steering and Cancel](#steering-and-cancel). Default `false`. Any other value stops the server from starting. Ignored in demo mode. |
| `COLLOQUY_ADDRESS` | Listen address. Default `127.0.0.1:8737`. |
| `COLLOQUY_ORIGIN` | The one origin browsers may use. Default `http://` plus the address. Required if the address is not loopback. |
| `COLLOQUY_TURN_GRACE_MS` | Optional. Whole number of milliseconds a finalized spoken turn waits for resumed speech before it is submitted. Default `800`. `0` disables the hold. Negative, non-numeric or overflowing values stop the server from starting. |

Requests must use the host in `COLLOQUY_ORIGIN`, so with the default you open
`http://127.0.0.1:8737`, not `localhost`. There is no login: anyone who can reach
the server can use the agent. To use another machine, put an authenticating TLS
proxy in front that keeps the `Host` header, and set `COLLOQUY_ORIGIN` to its
`https://` origin. Browsers only allow the microphone on HTTPS or loopback.

## Steering and Cancel

With `STAVROBOT_STEER=true`, a correction reaches Stavrobot while it's still
working on your last message. It needs a Stavrobot whose OpenAI-compatible API
supports steering, so leave it off unless yours does.

Type or say the correction as usual. Colloquy sends it as soon as Stavrobot has
started answering the message before it, without waiting for the reply to end.
Then one of two things happens:

- Stavrobot works it into the reply in progress. The old reply ends where it is,
  and the updated answer appears under your correction. You can send several.
- It arrives too late for that, and gets a reply of its own. Both replies stay.

A **Cancel** button appears next to Stop while there's work that Stavrobot says
it can cancel. Press it, or type `/stop` and send. Saying "stop" does nothing
special: it's sent as an ordinary message.

| | Cancel or `/stop` | Stop |
|---|---|---|
| Session and microphone | Stay on | End |
| Stavrobot | Is asked to stop the work | Is not asked. Colloquy just stops listening for the reply, and the work may carry on |

Cancel stops only the oldest running reply and corrections already steered into
it. A correction that got its own reply, or has not been confirmed as steered
into the cancelled reply, keeps running until Stavrobot stops it or it finishes.
Speech held before pressing Cancel and corrections still queued locally are
discarded. Speech and messages sent after pressing Cancel are kept, and go to
Stavrobot once the request to cancel has been answered. Audio belonging to other
replies keeps playing.

Cancel can't undo anything. Whatever a tool already did stays done, and a tool
that's running may still finish. If cancelling is refused, fails or takes more
than 10 seconds, the page says so and the reply may continue.

Colloquy only asks to cancel requests it sent itself. It also only follows a
correction from one of its own requests to another. If Stavrobot reports a merge
with anything else, that reply fails.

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

These come from what Stavrobot's API currently offers. The first two apply
without [steering](#steering-and-cancel), which is the default and the only
behaviour in demo mode:

- Messages are sent in order, one assistant request at a time. The next message
  waits locally until the previous request has finished or failed. A request with
  no response headers after 30 seconds is reported as failed, and later messages
  then proceed. A reply that keeps streaming holds later messages until it ends
  or you press Stop.
- A correction does not steer work in progress. Interrupting stops speech only,
  so the earlier reply's text keeps arriving and the correction waits in the queue
  until the earlier request finishes or fails. Earlier work, including tool
  actions, continues.

These apply either way:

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
- If detected sound continues for 5 seconds with no recognized words, paused
  speech resumes.

## Development

    go vet ./...
    go test -race ./...

The Go tests use local substitutes for Soniox and Stavrobot, plus fake providers
for the session controller. They cover serial request ordering and overlap,
failure recovery, dropping queued requests and held speech on stop, turn grace
merging, delayed recognition, noise, withdrawn continuations, recognition
failure, zero grace, duplicate endpoints and config parsing. For steering they
cover long-running tools, several corrections in either reporting order, late
corrections, cancellation and its failures, lost streams and disconnects. They do
not run the page's JavaScript, and none of them talks to a real Stavrobot. The shared contracts are in
[docs/contracts.md](docs/contracts.md).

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

It covers typed turns, including `/stop` with nothing to cancel; spoken English, Greek and mixed turns; a short pause inside
a sentence; an unfinished sentence; two spoken fragments with a 0.7 s pause merged
into one turn; interrupting a long reply and waiting for the queued correction
after the interrupted reply's text ends; short noise during a reply; a failing
assistant; a rejected Soniox key; Stop during a reply; starting again after Stop;
release of the microphone and audio; the timing panel; console errors and content
security policy violations. It doesn't exercise steering or the Cancel button,
because the demo assistant supports neither. Every scenario runs in demo mode against real Soniox
with synthetic speech from a fake microphone, and no real assistant is
contacted. It prints the delays it measured and leaves screenshots for desktop,
tablet and phone widths, trace JSON and server logs in `checks/output`.

Measured delays use the synthetic microphone tap and the page's audio output
clock. The local speech detector can fire about 300 ms early at the quiet end of a
sentence, so the panel check allows 150 ms early and 400 ms late. Playback timing
uses the median delivery delay between audio-context suspensions. Synthetic speech
and Soniox recognition vary between runs, so checks use tolerance thresholds and a
transcript word recall of at least 0.8. The checks do not exercise a real
microphone, speaker echo, other browsers, a real microphone permission refusal or a
real Stavrobot.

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
7. Against a real Stavrobot: interrupt a long reply with a correction and check
   that the correction waits until the earlier reply finishes, then stop it and
   check the error shown.
8. With `STAVROBOT_STEER=true`: correct a reply while a slow tool runs, then
   cancel one with the button and one with `/stop`. Check what the tool actually
   did.
