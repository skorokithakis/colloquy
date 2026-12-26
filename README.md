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
| `COLLOQUY_ADDRESS` | Listen address. Default `127.0.0.1:8737`. |
| `COLLOQUY_ORIGIN` | The one origin browsers may use. Default `http://` plus the address. Required if the address is not loopback. |

Requests must use the host in `COLLOQUY_ORIGIN`, so with the default you open
`http://127.0.0.1:8737`, not `localhost`. There is no login: anyone who can reach
the server can use the agent. To use another machine, put an authenticating TLS
proxy in front that keeps the `Host` header, and set `COLLOQUY_ORIGIN` to its
`https://` origin. Browsers only allow the microphone on HTTPS or loopback.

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
submitted.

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

These come from what Stavrobot's API currently offers:

- Messages are sent in order, each once Stavrobot has started answering the one
  before. A request with no response headers after 30 seconds is reported as
  failed, and later messages then proceed.
- A correction does not steer work in progress. It is queued as a new message,
  and the earlier work, including tool actions, continues. Interrupting only
  stops the speech.
- Messages Stavrobot produces outside a request, such as reminders, never reach
  Colloquy.
- Some status and error messages arrive as ordinary reply text, so they are shown
  and spoken as if the assistant said them.
- A failed or disconnected request may still have been acted on. It is not sent
  again.

And in speech:

- A very long reply is read aloud only in part. All of it is shown.
- Recognition is hinted for English and Greek.
- A short pause can end your turn, especially after words that already make a
  whole sentence, but sometimes in the middle of one. What follows is a new turn
  and stops the speech of the reply to the first.
- Each spoken phrase is synthesized in one language, chosen by whether Greek or
  Latin letters prevail. Words in the other language may be mispronounced, as
  may Greek written in Latin letters.
- If detected sound continues for 5 seconds with no recognized words, paused
  speech resumes.

## Development

    go vet ./...
    go test -race ./...

The tests use local substitutes for Soniox and Stavrobot. They do not run the
page's JavaScript. The shared contracts are in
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

It covers typed turns; spoken English, Greek and mixed turns; pauses inside a
sentence; interrupting a long reply; short noise during a reply; a failing
assistant; a rejected Soniox key; Stop during a reply; starting again after Stop;
release of the microphone and audio; the timing panel; console errors and content
security policy violations. It prints the delays it measured and leaves
screenshots, traces and server logs in `checks/output`.

A person still has to check, with real keys:

1. Speak to it through a real microphone and headset, in a room with ordinary
   noise. Cough and tap the microphone during a reply.
2. Judge how the voice sounds and pronounces English, Greek and a mixture.
3. Refuse the microphone permission, and separately unplug the headset during a
   session. Typing still works.
4. Repeat in each other browser you use, watching its console.
5. Play replies through speakers, to see whether the echo makes the assistant
   interrupt itself.
6. Check that the browser's recording indicator turns off after Stop.
7. Against a real Stavrobot: interrupt a long reply with a correction and note
   how it handles the queued message, then stop it and check the error shown.
