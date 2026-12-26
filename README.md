# Colloquy

A single-user voice conversation with Stavrobot in the browser. The server holds
all provider credentials; the browser only talks to the server.

## Setup

Go 1.24 or later is the only tool needed to build. To run you also need a Soniox
API key and a reachable Stavrobot with its API key.

Set the variables below in the server's environment, from a secret store or a
file only you can read. Keep keys out of the repository, the command line and the
browser. Then:

    go build
    ./colloquy

Open the address it logs. The page is embedded in the executable.

## Configuration

All settings are environment variables, read by the server only. The server does
not start without the required ones.

| Variable | Meaning |
|---|---|
| `SONIOX_API_KEY` | Required. Key for a Soniox project in the US region. |
| `SONIOX_VOICE` | Required. A Soniox voice name or cloned voice identifier. |
| `STAVROBOT_URL` | Required. Base URL of Stavrobot's OpenAI-compatible API, **including `/v1`**. Use HTTPS unless it is on the same machine. |
| `STAVROBOT_API_KEY` | Required. Stavrobot credential. |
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
| Microphone audio, continuously while the microphone is on, silence included | Soniox speech-to-text, US cloud |
| Text of each spoken phrase of a reply | Soniox text-to-speech, US cloud |
| Typed messages and finished spoken turns | Your Stavrobot, and whatever model and tool providers it uses |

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

Not covered by the tests. Run them with real keys, a headset and a harmless
Stavrobot request:

1. Allow the microphone. Check the browser console shows no content security
   policy or audio worklet errors. Repeat in each browser you use.
2. Type a message, then speak one. Each appears once and gets a spoken reply.
3. Speak English, then Greek, then a sentence mixing both. Judge the transcript,
   the voice and the pronunciation.
4. Interrupt a long reply with a correction. Audio stops at once and does not
   return; note how Stavrobot handles the queued correction.
5. Cough or tap the microphone during a reply. It resumes where it paused.
6. Type while speaking during a reply. Nothing plays over you.
7. Refuse the permission, and separately unplug the headset. Typing still works.
8. Press Stop during a reply. Audio ends and the browser's recording indicator
   turns off.
9. Stop Stavrobot, then use a wrong Soniox key. A short error appears, with no
   provider details.
