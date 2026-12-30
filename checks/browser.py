#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = ["playwright==1.59.0"]
# ///
"""Check the real page, server and Soniox with a simulated microphone.

    checks/browser.py [scenario ...]    run the named scenarios, or all of them
    checks/browser.py --list            list the scenarios

Needs SONIOX_API_KEY, SONIOX_VOICE and SONIOX_REGION in the environment, and Go.
Every run is billed by Soniox. The server runs with --demo, so no assistant is
contacted. Install the browser once with
`uv run --with playwright==1.59.0 playwright install chromium`.

Output (screenshots, traces, server logs) goes to checks/output, synthetic speech
to checks/cache. Both are ignored by git.
"""

import argparse
import array
import contextlib
import hashlib
import json
import os
import random
import signal
import socket
import subprocess
import sys
import time
import unicodedata
import urllib.request
import wave
from collections.abc import Callable, Iterator
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from playwright.sync_api import Browser, ConsoleMessage, Page, Playwright, sync_playwright

CHECKS = Path(__file__).resolve().parent
REPOSITORY = CHECKS.parent
CACHE = CHECKS / "cache"
OUTPUT = CHECKS / "output"

SPEAKER_VOICE = "Daniel"
# When a sound breaks into the story, counted from the opening of the microphone.
BREAK_IN_SECONDS = 14
# The story is asked for this long before the sound, so that the sound arrives in
# the middle of the first sentence. Later sentence boundaries move too much from
# run to run to aim between them.
STORY_LEAD_SECONDS = 5
WAVE_RATE = 48000
# Long enough that the fake device never reaches the end of its file.
WAVE_SECONDS = 120
# The page's microphone signal is digital silence between utterances.
MICROPHONE_LOUD = 0.01
OUTPUT_AUDIBLE = 0.001
DUCKED_GAIN = 0.25
# The page's detector and this script's tap see the same speech through
# different frame sizes and thresholds. The detector also raises its noise floor
# during long speech, so it can miss the quiet end of a sentence and count from up
# to about 300 ms too early. The panel is only a guide. The delays this script
# reports come from the microphone signal.
PANEL_LATE_MILLISECONDS = 400
PANEL_EARLY_MILLISECONDS = 150
REJECTED_KEY = "rejected-key-for-the-browser-check"
VIEWPORTS = {"desktop": (1280, 800), "tablet": (768, 1024), "phone": (390, 844)}

SAMPLES: dict[str, tuple[str, str]] = {
    "english": ("en", "Can you check the latest deployment?"),
    "greek": ("el", "Μπορείς να ελέγξεις το τελευταίο deployment;"),
    "mixed": ("el", "Θέλω να κάνεις ένα rollback, and then send me the error logs."),
    "pause_sentence": ("en", "I would like you to check the deployment, before we leave for lunch today."),
    "pause_unfinished": ("en", "Can you check the ... latest deployment?"),
    "pause_first": ("en", "I would like you to check the deployment"),
    "pause_second": ("en", "before we leave for lunch today."),
    # No sentence ends inside it, so that the correction stays one turn even if the
    # server's hold after an endpoint were not there.
    "interruption": ("en", "Actually, tell me about the weather instead."),
}

# Everything here only observes. The page receives the real microphone stream and
# plays through its own unchanged graph; the taps are extra connections whose
# output is silent. Neither loads a worklet module, which the page's content
# security policy would forbid.
#
# The microphone is tapped with a ScriptProcessorNode, which is deprecated and
# can skip audio. The output must not be: it has to be known exactly which output
# samples played and which gain was applied to them. ScriptProcessorNode loses
# and repeats buffers, and its callbacks can run long after their audio was
# rendered, so the output is instead read through a MediaStreamTrackProcessor,
# which queues every sample. Beside the audio it carries a counter from the same
# graph, whose every sample is its own frame number on the context's clock.
#
# The page ducks playback with a gain node instead of suspending its audio
# context, so check.gainChanges records each value set on the gain of the node
# that feeds the destination. Suspensions are still tracked for delivery delay
# correction should the browser suspend the context for its own reasons. Wall
# times follow from the frame number and from the typical (median) delay of
# delivery between the same two suspensions, which is one interval when none
# occur. The quickest delay would not do: rendering runs ahead in bursts, which
# would place audio before the change that let it play.
INSTRUMENTATION = """
(() => {
  const check = window.check = {
    microphone: [], outputTaps: [], earlierOutputTaps: [], sent: [], received: [], violations: [],
    tracks: [], contexts: [], states: [], streams: [], outputLatency: null,
    outputGainParameters: [], gainChanges: [],
  };
  const now = () => performance.now();
  document.addEventListener("securitypolicyviolation", (event) => {
    check.violations.push(`${event.violatedDirective} ${event.blockedURI}`);
  });

  const OriginalAudioContext = window.AudioContext;
  const originalConnect = AudioNode.prototype.connect;
  const tap = (context, blocks) => {
    const processor = context.createScriptProcessor(256, 1, 1);
    processor.onaudioprocess = ({inputBuffer}) => {
      const samples = inputBuffer.getChannelData(0);
      let squares = 0;
      for (const sample of samples) squares += sample * sample;
      const end = now();
      blocks.push([end - inputBuffer.duration * 1000, end, Math.sqrt(squares / samples.length)]);
    };
    originalConnect.call(processor, context.destination);
    return processor;
  };

  window.AudioContext = class extends OriginalAudioContext {
    constructor(...parameters) {
      super(...parameters);
      check.contexts.push(this);
      // Set up now, so that the counter is running long before any audio. Only a
      // context that connects something to its destination counts as output.
      observers.set(this, observeOutput(this));
      this.addEventListener("statechange", () => check.states.push({at: now(), state: this.state}));
    }

    resume() {
      if (this.state === "suspended") observers.get(this)?.observed.suspensions.push({position: this.currentTime, resumed: now()});
      return super.resume();
    }
  };

  // A float holds every integer up to 2 ** 24, far more than this many frames.
  const countedSeconds = 300;
  const observeOutput = (context) => {
    const rate = context.sampleRate;
    const observed = {sampleRate: rate, quanta: [], suspensions: [], breaks: [], uncounted: 0};

    const numbers = context.createBuffer(1, rate * countedSeconds, rate);
    const data = numbers.getChannelData(0);
    for (let frame = 0; frame < data.length; frame++) data[frame] = frame + 1;
    const counter = context.createBufferSource();
    counter.buffer = numbers;
    const firstFrame = (Math.ceil(context.currentTime * rate / 128) + 10) * 128;
    const merger = context.createChannelMerger(2);
    const audio = context.createGain();
    originalConnect.call(audio, merger, 0, 0);
    originalConnect.call(counter, merger, 0, 1);
    counter.start(firstFrame / rate);
    const destination = context.createMediaStreamDestination();
    originalConnect.call(merger, destination);

    const [track] = destination.stream.getAudioTracks();
    const reader = new MediaStreamTrackProcessor({track, maxBufferSize: 65535}).readable.getReader();
    let previous = 0;
    let quantum = null;
    let squares = 0;
    const read = async () => {
      for (;;) {
        const {value, done} = await reader.read();
        if (done) return;
        const arrived = now();
        const samples = new Float32Array(value.numberOfFrames);
        const numbered = new Float32Array(value.numberOfFrames);
        value.copyTo(samples, {planeIndex: 0, format: "f32-planar"});
        value.copyTo(numbered, {planeIndex: 1, format: "f32-planar"});
        value.close();
        numbered.forEach((number, index) => {
          if (number === 0 && previous === 0) {
            if (samples[index] !== 0) observed.uncounted++;
            return;
          }
          if (previous !== 0 && number !== previous + 1) observed.breaks.push([previous, number]);
          previous = number;
          const frame = firstFrame + number - 1;
          quantum ??= Math.floor(frame / 128);
          squares += samples[index] * samples[index];
          if (frame % 128 === 127) {
            observed.quanta.push([quantum * 128 / rate, arrived, Math.sqrt(squares / 128)]);
            quantum = null;
            squares = 0;
          }
        });
      }
    };
    void read();
    return {audio, observed};
  };

  // The number of suspensions of its context before a quantum played.
  const interval = ({sampleRate, suspensions}, position) =>
    suspensions.filter((s) => s.position < position + 64 / sampleRate).length;

  // Why the output, and so what is concluded from it, cannot be trusted.
  check.recordingFaults = () => [...check.earlierOutputTaps, ...check.outputTaps].flatMap((tap) => {
    const faults = [];
    if (tap.breaks.length > 0 || tap.uncounted > 0) {
      faults.push(`the output was not recorded exactly: ${tap.breaks.length} breaks, ${tap.uncounted} samples unnumbered`);
    }
    const early = tap.quanta.filter(([position, arrived]) => {
      const index = interval(tap, position);
      return index > 0 && arrived < tap.suspensions[index - 1].resumed;
    });
    if (early.length > 0) {
      faults.push(`${early.length} quanta from after a suspension arrived before the context was resumed`);
    }
    return faults;
  });

  // [start, end, level] in wall milliseconds.
  check.output = () => check.outputTaps.flatMap((tap) => {
    const {sampleRate, quanta} = tap;
    const length = 128 / sampleRate;
    const delays = [];
    for (const [position, arrived] of quanta) {
      (delays[interval(tap, position)] ??= []).push(arrived - (position + length) * 1000);
    }
    const typical = delays.map((values) => values.toSorted((a, b) => a - b)[values.length >> 1]);
    return quanta.map(([position, , level]) => {
      const delay = typical[interval(tap, position)];
      return [position * 1000 + delay, (position + length) * 1000 + delay, level];
    });
  });

  const value = Object.getOwnPropertyDescriptor(AudioParam.prototype, "value");
  Object.defineProperty(AudioParam.prototype, "value", {
    configurable: value.configurable,
    enumerable: value.enumerable,
    get() {
      return value.get.call(this);
    },
    set(newValue) {
      if (check.outputGainParameters.includes(this)) check.gainChanges.push({at: now(), value: newValue});
      return value.set.call(this, newValue);
    },
  });

  const observers = new WeakMap();
  AudioNode.prototype.connect = function (target, ...rest) {
    const result = originalConnect.call(this, target, ...rest);
    if (target instanceof AudioDestinationNode && check.contexts.includes(this.context)) {
      if (this instanceof GainNode) check.outputGainParameters.push(this.gain);
      const {audio, observed} = observers.get(this.context);
      if (!check.outputTaps.includes(observed)) check.outputTaps.push(observed);
      originalConnect.call(this, audio);
      check.outputLatency = {base: this.context.baseLatency, output: this.context.outputLatency};
    }
    return result;
  };

  const originalGetUserMedia = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
  navigator.mediaDevices.getUserMedia = async (constraints) => {
    const stream = await originalGetUserMedia(constraints);
    check.streams.push(now());
    check.tracks.push(...stream.getTracks());
    const context = new OriginalAudioContext();
    originalConnect.call(context.createMediaStreamSource(stream), tap(context, check.microphone));
    await context.resume();
    return stream;
  };

  window.WebSocket = class extends WebSocket {
    constructor(...parameters) {
      super(...parameters);
      check.socket = this;
      this.addEventListener("message", ({data}) => {
        if (typeof data === "string") check.received.push({at: now(), ...JSON.parse(data)});
        else check.received.push({at: now(), type: "audio", data: {segment: new DataView(data).getUint32(0)}});
      });
    }
    send(frame) {
      if (typeof frame === "string") check.sent.push({at: now(), ...JSON.parse(frame)});
      super.send(frame);
    }
  };
})();
"""


class CheckFailed(Exception):
    """A scenario cannot continue."""


@dataclass
class Result:
    name: str
    failures: list[str] = field(default_factory=list)
    measurements: dict[str, Any] = field(default_factory=dict)

    def check(self, passed: bool, failure: str) -> None:
        if not passed:
            self.failures.append(failure)


# Sound


def read_samples(path: Path) -> array.array:
    with wave.open(str(path), "rb") as file:
        return array.array("h", file.readframes(file.getnframes()))


def write_samples(path: Path, samples: array.array) -> None:
    with wave.open(str(path), "wb") as file:
        file.setnchannels(1)
        file.setsampwidth(2)
        file.setframerate(WAVE_RATE)
        file.writeframes(samples.tobytes())


def trim(samples: array.array) -> array.array:
    """Remove the silence around speech, so that its times in a scenario are exact."""
    loud = [index for index, sample in enumerate(samples) if abs(sample) > 500]
    return samples[loud[0] : loud[-1] + 1]


def speech(name: str) -> array.array:
    language, text = SAMPLES[name]
    region = os.environ["SONIOX_REGION"]
    host = f"tts-rt.{region}.soniox.com" if region else "tts-rt.soniox.com"
    request = {
        "model": "tts-rt-v2",
        "language": language,
        "voice": SPEAKER_VOICE,
        "audio_format": "wav",
        "sample_rate": WAVE_RATE,
        "text": text,
    }
    digest = hashlib.sha256(json.dumps(request, sort_keys=True).encode()).hexdigest()[:16]
    path = CACHE / f"{name}-{digest}.wav"
    if not path.exists():
        post = urllib.request.Request(
            f"https://{host}/tts",
            data=json.dumps(request).encode(),
            headers={
                "Authorization": f"Bearer {os.environ['SONIOX_API_KEY']}",
                "Content-Type": "application/json",
                # Soniox's front end answers 403 to urllib's default.
                "User-Agent": "colloquy-browser-check",
            },
        )
        with urllib.request.urlopen(post, timeout=60) as response:
            audio = response.read()
        CACHE.mkdir(exist_ok=True)
        partial = path.with_suffix(".partial")
        partial.write_bytes(audio)
        partial.rename(path)
    return trim(read_samples(path))


def bursts() -> array.array:
    """Short noise bursts, like knocks on the microphone.

    Steady noise would be removed by the browser's noise suppression.
    """
    generator = random.Random(1)
    samples = array.array("h")
    for _ in range(4):
        length = WAVE_RATE // 10
        samples.extend(int(generator.uniform(-0.6, 0.6) * 32767 * (1 - index / length)) for index in range(length))
        samples.extend([0] * (WAVE_RATE // 10))
    return samples


def scenario_sound(path: Path, sounds: list[tuple[float, array.array]]) -> None:
    samples = array.array("h", [0]) * (WAVE_RATE * WAVE_SECONDS)
    for start, sound in sounds:
        offset = int(start * WAVE_RATE)
        samples[offset : offset + len(sound)] = sound
    write_samples(path, samples)


# Server


def clean_environment() -> dict[str, str]:
    return {
        name: value
        for name, value in os.environ.items()
        if not name.startswith(("STAVROBOT_", "SONIOX_", "SYMPHONY_", "COLLOQUY_"))
    }


def build_server() -> Path:
    executable = OUTPUT / "colloquy"
    subprocess.run(["go", "build", "-o", str(executable), "."], cwd=REPOSITORY, env=clean_environment(), check=True)
    return executable


@contextlib.contextmanager
def server(executable: Path, name: str, key: str) -> Iterator[str]:
    """Run the demo server on a free loopback port and yield its origin."""
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        address = f"127.0.0.1:{probe.getsockname()[1]}"
    environment = {
        "PATH": os.environ["PATH"],
        "HOME": os.environ["HOME"],
        "SONIOX_API_KEY": key,
        "SONIOX_VOICE": os.environ["SONIOX_VOICE"],
        "SONIOX_REGION": os.environ["SONIOX_REGION"],
        "COLLOQUY_ADDRESS": address,
    }
    log = OUTPUT / f"{name}-server.log"
    with log.open("wb") as file:
        process = subprocess.Popen([str(executable), "--demo"], env=environment, stdout=file, stderr=file)
        try:
            deadline = time.monotonic() + 10
            while True:
                if process.poll() is not None:
                    raise RuntimeError(f"the server exited, see {log}")
                with socket.socket() as client:
                    if client.connect_ex(("127.0.0.1", int(address.rsplit(":", 1)[1]))) == 0:
                        break
                if time.monotonic() > deadline:
                    raise RuntimeError(f"the server did not listen, see {log}")
                time.sleep(0.05)
            variables = Path(f"/proc/{process.pid}/environ").read_bytes().split(b"\0")
            if any(variable.startswith(b"STAVROBOT_") for variable in variables):
                raise RuntimeError("the server has Stavrobot variables")
            yield f"http://{address}"
        finally:
            process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()


# Page


class Session:
    """One browser on the page, with its microphone fed from one file."""

    def __init__(self, page: Page, result: Result) -> None:
        self.page = page
        self.result = result

    def evaluate(self, expression: str) -> Any:
        return self.page.evaluate(expression)

    def wait(self, expression: str, description: str, seconds: float = 30) -> None:
        # Page.wait_for_function evaluates strings in the page, which the content
        # security policy forbids, so poll from here.
        deadline = time.monotonic() + seconds
        while not self.evaluate(expression):
            if time.monotonic() > deadline:
                raise CheckFailed(f"no {description} within {seconds:g} s")
            self.page.wait_for_timeout(50)

    def sleep(self, seconds: float) -> None:
        self.page.wait_for_timeout(seconds * 1000)

    def start(self) -> None:
        self.page.get_by_role("button", name="Start").click()
        self.wait("check.received.some((message) => message.type === 'session.ready')", "session", 15)

    def listen(self) -> None:
        self.wait(
            "document.getElementById('microphone').textContent !== 'Starting microphone…' "
            "&& check.microphone.length > 0",
            "microphone",
            15,
        )

    def say(self, text: str) -> None:
        self.page.get_by_role("textbox", name="Message").fill(text)
        self.page.get_by_role("button", name="Send").click()

    def messages(self, kind: str) -> list[dict[str, Any]]:
        return self.evaluate(f"check.received.filter((message) => message.type === {json.dumps(kind)})")

    def turns(self) -> list[dict[str, Any]]:
        return [{"at": message["at"], **message["data"]} for message in self.messages("turn.submitted")]

    def wait_turn(self, count: int, seconds: float = 30) -> dict[str, Any]:
        self.wait(
            f"check.received.filter((m) => m.type === 'turn.submitted').length >= {count}",
            f"submitted turn number {count}",
            seconds,
        )
        return self.turns()[count - 1]

    def reply(self, turn: int) -> str:
        return "".join(m["data"]["text"] for m in self.messages("reply.delta") if m["data"]["turn"] == turn)

    def wait_audible(self, after: float = 0, seconds: float = 30) -> None:
        self.wait(f"check.output().some((b) => b[0] >= {after} && b[2] > {OUTPUT_AUDIBLE})", "audible output", seconds)

    def wait_played_out(self, turn: int, seconds: float = 40) -> None:
        """Wait until the reply to turn has ended and all of its audio played."""
        finished = f"""(() => {{
          const ended = check.received.some((m) => m.type === 'reply.end' && m.data.turn === {turn});
          const segments = check.received.filter((m) => m.type === 'segment.start' && m.data.turn === {turn});
          return ended && segments.length > 0 && segments.every((segment) => check.sent.some((m) =>
            m.type === 'playback.progress' && m.data.finished && m.data.segment === segment.data.segment));
        }})()"""
        deadline = time.monotonic() + seconds
        while True:
            self.wait(finished, f"complete playback of turn {turn}", max(deadline - time.monotonic(), 1))
            # A further phrase may still be in synthesis.
            self.sleep(1.5)
            if self.evaluate(finished):
                return

    def blocks(self, name: str) -> list[list[float]]:
        return self.evaluate(f"check.{name}")

    def audible(self, start: float, end: float) -> list[list[float]]:
        output = self.evaluate("check.output()")
        return [block for block in output if start <= block[0] < end and block[2] > OUTPUT_AUDIBLE]

    def now(self) -> float:
        return self.evaluate("performance.now()")

    def errors(self) -> list[str]:
        return self.page.locator("#errors li").all_inner_texts()

    def panel(self) -> dict[str, str]:
        return {
            name: self.page.locator(f"#timing-{name}").text_content() or ""
            for name in ("turn", "text", "audio", "interruption")
        }

    def screenshots(self, name: str) -> None:
        for size, (width, height) in VIEWPORTS.items():
            self.page.set_viewport_size({"width": width, "height": height})
            if self.page.locator("details").get_attribute("open") is None:
                self.page.locator("summary").click()
            self.page.screenshot(path=OUTPUT / f"{name}-{size}.png", full_page=True)
            overflow = self.evaluate("document.documentElement.scrollWidth - document.documentElement.clientWidth")
            self.result.check(overflow <= 0, f"{size} page scrolls sideways by {overflow} px")

    def stop(self) -> None:
        """Press Stop and check that the microphone and audio are released."""
        self.page.get_by_role("button", name="Stop").click()
        released = (
            "check.tracks.every((track) => track.readyState === 'ended') "
            "&& check.contexts.every((context) => context.state === 'closed') "
            "&& check.socket.readyState === WebSocket.CLOSED"
        )
        try:
            self.wait(released, "release after Stop", 5)
        except CheckFailed as failure:
            states = self.evaluate(
                "({tracks: check.tracks.map((t) => t.readyState), "
                "contexts: check.contexts.map((c) => c.state), socket: check.socket.readyState})"
            )
            raise CheckFailed(f"{failure}: {states}") from failure


@contextlib.contextmanager
def browser_session(playwright: Playwright, origin: str, sound: Path, result: Result) -> Iterator[Session]:
    browser: Browser = playwright.chromium.launch(
        channel="chromium",
        args=["--use-fake-device-for-media-stream", f"--use-file-for-fake-audio-capture={sound}%noloop"],
        env=dict(clean_environment()),
    )
    try:
        context = browser.new_context(viewport={"width": 1280, "height": 800})
        context.grant_permissions(["microphone"], origin=origin)
        context.add_init_script(script=INSTRUMENTATION)
        page = context.new_page()
        problems: list[str] = []

        def console(message: ConsoleMessage) -> None:
            if message.type == "error":
                problems.append(f"console error: {message.text} ({message.location['url']})")

        page.on("console", console)
        page.on("pageerror", lambda error: problems.append(f"page error: {error.message}"))
        page.goto(origin)
        session = Session(page, result)
        try:
            yield session
        finally:
            # The evidence first, so that nothing found wrong below can lose it.
            page.screenshot(path=OUTPUT / f"{result.name}-final.png", full_page=True)
            violations = session.evaluate("check.violations")
            result.failures.extend(problems)
            result.failures.extend(f"content security policy violation: {violation}" for violation in violations)
            trace = session.evaluate(
                "({sent: check.sent, received: check.received, states: check.states, streams: check.streams, "
                "outputLatency: check.outputLatency, microphone: check.microphone, output: check.output(), "
                "outputTaps: check.outputTaps, earlierOutputTaps: check.earlierOutputTaps, "
                "gainChanges: check.gainChanges})"
            )
            (OUTPUT / f"{result.name}-trace.json").write_text(json.dumps(trace))
            result.failures.extend(session.evaluate("check.recordingFaults()"))
    finally:
        browser.close()


# Measurements and shared checks


def words(text: str) -> list[str]:
    plain = "".join(c for c in unicodedata.normalize("NFD", text.casefold()) if not unicodedata.combining(c))
    return "".join(c if c.isalnum() else " " for c in plain).split()


def check_transcript(result: Result, turn: dict[str, Any], expected: str) -> None:
    heard = words(turn["text"])
    wanted = words(expected)
    recall = sum(word in heard for word in wanted) / len(wanted)
    result.measurements["transcript"] = turn["text"]
    result.measurements["transcript word recall"] = round(recall, 2)
    result.check(turn["source"] == "speech", f"turn source is {turn['source']}")
    result.check(recall >= 0.8, f"transcript {turn['text']!r} does not match {expected!r}")


def measure_reply_delay(session: Session, turn: dict[str, Any]) -> None:
    """End of speech in the microphone signal to first audible output."""
    measurements = session.result.measurements
    loud = [b for b in session.blocks("microphone") if b[2] > MICROPHONE_LOUD and b[0] < turn["at"]]
    if not loud:
        raise CheckFailed("the microphone signal had no speech before the turn")
    if any(b[2] > MICROPHONE_LOUD and b[0] >= turn["at"] for b in session.blocks("microphone")):
        raise CheckFailed("speech went on after the turn was submitted, so the turn holds only part of it")
    onset, end = loud[0][0], loud[-1][1]
    early = session.audible(0, end)
    session.result.check(not early, "there was audible output before the speech ended")
    output = session.audible(end, float("inf"))
    if not output:
        raise CheckFailed("no audible output after the speech")
    measurements["speech length seen by the page, ms"] = round(end - onset)
    measurements["end of speech to submitted turn, ms"] = round(turn["at"] - end)
    measurements["END OF SPEECH TO FIRST AUDIBLE OUTPUT, ms"] = round(output[0][0] - end)
    measurements["panel"] = session.panel()
    measurements["turn to last reply word, ms"] = round(
        max(m["at"] for m in session.messages("reply.delta") if m["data"]["turn"] == turn["turn"]) - turn["at"]
    )
    measurements["turn to first reply audio received, ms"] = round(
        next(m["at"] for m in session.messages("audio") if m["at"] > turn["at"]) - turn["at"]
    )
    measurements["turn to first audible output, ms"] = round(output[0][0] - turn["at"])
    check_panel_turn(session, turn["at"] - end)
    interruption = session.panel()["interruption"]
    session.result.check(interruption == "–", f"the panel shows an interruption with nothing playing: {interruption}")


def check_panel_turn(session: Session, measured: float) -> None:
    shown = session.panel()["turn"]
    session.result.check(
        shown.endswith(" ms")
        and -PANEL_EARLY_MILLISECONDS <= int(shown.removesuffix(" ms")) - measured <= PANEL_LATE_MILLISECONDS,
        f"the panel's end of speech to submitted turn is {shown!r}, measured {measured:.0f} ms",
    )


def check_echo(session: Session, turn: dict[str, Any], prefix: str) -> None:
    session.wait_played_out(turn["turn"])
    reply = session.reply(turn["turn"])
    session.result.check(reply == prefix + turn["text"], f"reply is {reply!r}")
    shown = session.page.locator("#conversation li").nth(turn["turn"] - 1).inner_text()
    session.result.check(turn["text"] in shown and reply in shown, f"conversation shows {shown!r}")


def check_no_errors(session: Session) -> None:
    errors = session.errors()
    session.result.check(not errors, f"page shows errors: {errors}")


def duck_change(session: Session, onset: float) -> dict[str, float]:
    """Return the first gain change that ducks playback around onset."""
    # The microphone tap can report onset slightly late on the main thread.
    change = next(
        (
            change
            for change in session.evaluate("check.gainChanges")
            if change["at"] >= onset - 300 and change["value"] < 1
        ),
        None,
    )
    if change is None:
        raise CheckFailed("playback was not ducked")
    return change


def ducked_at(session: Session, onset: float) -> float:
    return duck_change(session, onset)["at"]


def output_delivery_allowance(session: Session) -> float:
    """How long rendered audio may still play after a cancel or confirmation."""
    latency = session.evaluate("check.outputLatency")
    if not latency:
        return 100
    # Rendering runs ahead in bursts, so allow at least the late-delivery threshold.
    return max(100, (latency["base"] + latency["output"]) * 1000)


def restored_at(session: Session, ducked: float) -> float:
    """Return when playback returned to full volume after the duck at ducked."""
    restored = next(
        (
            change["at"]
            for change in session.evaluate("check.gainChanges")
            if change["at"] >= ducked and change["value"] == 1
        ),
        None,
    )
    if restored is None:
        raise CheckFailed("playback was not restored to full volume")
    return restored


def duck_evidence(session: Session, onset: float, until: float) -> dict[str, Any]:
    """Describe the duck that lowered the output and what was delivered late."""
    # In one evaluation, because audio goes on arriving.
    snapshot = session.evaluate("({taps: check.outputTaps, wall: check.output(), gains: check.gainChanges})")
    [tap], wall, gains = snapshot["taps"], snapshot["wall"], snapshot["gains"]
    late = [
        (round(position, 4), round(level, 3))
        for (position, arrived, level), block in zip(tap["quanta"], wall, strict=True)
        if level > OUTPUT_AUDIBLE and onset < arrived < until and arrived - block[1] > 100
    ]
    return {
        "playback gain changes, (ms after onset, gain)": [
            (round(change["at"] - onset, 1), change["value"])
            for change in gains
            if onset <= change["at"] <= until
        ],
        "audible quanta delivered over 100 ms late, (context seconds, level)": late,
    }


def spoken_turn(session: Session, expected: str, prefix: str, screenshot: str) -> None:
    session.start()
    session.listen()
    turn = session.wait_turn(1, 40)
    session.wait(
        f"""check.microphone.some((b) => b[2] > {MICROPHONE_LOUD})
      && performance.now() - check.microphone.findLast((b) => b[2] > {MICROPHONE_LOUD})[1] > 4000""",
        "silence after the speech",
        40,
    )
    texts = [t["text"] for t in session.turns()]
    if len(texts) != 1:
        raise CheckFailed(f"the speech became {len(texts)} turns: {texts}")
    check_transcript(session.result, turn, expected)
    session.wait_audible(turn["at"])
    check_echo(session, turn, prefix)
    measure_reply_delay(session, turn)
    check_no_errors(session)
    if screenshot:
        session.screenshots(screenshot)
    session.stop()


def story_then_sound(session: Session) -> tuple[dict[str, Any], float]:
    """Play the long reply until the sound in the file arrives, and return its onset."""
    session.start()
    session.listen()
    ask_at = (BREAK_IN_SECONDS - STORY_LEAD_SECONDS) * 1000
    session.wait(f"performance.now() - check.streams[0] >= {ask_at}", "time to ask for the story", 20)
    session.say("Tell me a story.")
    story = session.wait_turn(1)
    session.wait_audible(seconds=15)
    session.wait(f"check.microphone.some((b) => b[2] > {MICROPHONE_LOUD})", "sound in the microphone signal", 40)
    onset = next(b[0] for b in session.blocks("microphone") if b[2] > MICROPHONE_LOUD)
    session.result.check(bool(session.audible(onset - 300, onset)), "the reply was not audible when the sound started")
    return story, onset


# Scenarios


def typed(session: Session) -> None:
    session.start()
    session.listen()
    text = "Hello from the keyboard."
    clicked = session.now()
    session.say(text)
    turn = session.wait_turn(1)
    session.wait_audible(clicked)
    check_echo(session, turn, "You said: ")
    session.result.check(turn["source"] == "typed" and turn["text"] == text, f"turn is {turn}")
    session.result.measurements["send to first audible output, ms"] = round(
        session.audible(clicked, 1e12)[0][0] - clicked
    )
    session.result.measurements["panel"] = session.panel()
    for row in ("turn", "interruption"):
        session.result.check(session.panel()[row] == "–", f"a typed turn filled the panel's {row} row")
    check_no_errors(session)
    session.result.check(session.page.locator("#cancel").count() == 0, "Cancel button is shown")
    # /stop is ordinary typed text, not a command.
    session.say("/stop")
    stop_turn = session.wait_turn(2)
    session.result.check(stop_turn["source"] == "typed" and stop_turn["text"] == "/stop", f"turn is {stop_turn}")
    check_echo(session, stop_turn, "You said: ")
    check_no_errors(session)
    session.stop()


def english(session: Session) -> None:
    spoken_turn(session, SAMPLES["english"][1], "You said: ", "english")


def greek(session: Session) -> None:
    spoken_turn(session, SAMPLES["greek"][1], "Είπατε: ", "greek")


def mixed(session: Session) -> None:
    # The demo answers in the language of most letters, here English.
    spoken_turn(session, SAMPLES["mixed"][1], "You said: ", "mixed")


def pause(session: Session) -> None:
    spoken_turn(session, SAMPLES["pause_sentence"][1], "You said: ", "")


def pause_unfinished(session: Session) -> None:
    spoken_turn(session, "Can you check the latest deployment?", "You said: ", "")


def interruption(session: Session) -> None:
    result = session.result
    story, onset = story_then_sound(session)
    correction = session.wait_turn(2, 40)
    check_transcript(result, correction, SAMPLES["interruption"][1])
    ducked = ducked_at(session, onset)
    result.measurements["ONSET OF INTERRUPTING SPEECH TO DUCKED OUTPUT, ms"] = round(ducked - onset)
    result.check(ducked - onset < 1000, f"output stayed at full volume {ducked - onset:.0f} ms after speech started")
    silent_blocks = session.audible(onset, correction["at"])
    if not silent_blocks:
        raise CheckFailed("nothing was playing when the speech started")
    cancels = session.messages("playback.cancel")
    if cancels:
        silent = cancels[0]["at"] + output_delivery_allowance(session)
    else:
        # Ducked playback continues, so a short reply can drain before
        # recognition confirms the interruption and correctly get no cancel.
        confirmation = next(
            (
                message
                for message in session.messages("transcript")
                if message["at"] >= onset
                and (message["data"]["stable"] or message["data"]["provisional"])
            ),
            None,
        )
        if confirmation is None:
            raise CheckFailed("the interruption was never recognized")
        silent = confirmation["at"] + output_delivery_allowance(session)
    result.measurements["ONSET OF INTERRUPTING SPEECH TO SILENT OUTPUT, ms"] = round(silent - onset)
    result.measurements["silence before the correction was submitted, ms"] = round(correction["at"] - silent)

    # The assistant answers one message at a time, so the correction is answered
    # only once the story has streamed to its end.
    session.wait(
        f"check.received.some((m) => m.type === 'reply.end' && m.data.turn === {story['turn']})",
        "end of the interrupted reply",
        60,
    )
    session.wait_played_out(correction["turn"])
    story_end = next(m["at"] for m in session.messages("reply.end") if m["data"]["turn"] == story["turn"])
    story_deltas = [m for m in session.messages("reply.delta") if m["data"]["turn"] == story["turn"]]
    correction_deltas = [m for m in session.messages("reply.delta") if m["data"]["turn"] == correction["turn"]]
    text_started = correction_deltas[0]["at"]
    answered = next(m["at"] for m in session.messages("segment.start") if m["data"]["turn"] == correction["turn"])
    output = session.audible(answered, float("inf"))
    if not output:
        raise CheckFailed("the correction's reply was not audible")
    result.check(text_started >= story_end, "the correction was answered before the interrupted reply ended")
    grown = sum(len(m["data"]["text"]) for m in story_deltas if m["at"] > correction["at"])
    result.check(grown > 0, "the interrupted reply's text did not continue")
    result.check(
        session.reply(story["turn"]).endswith("leaving an extra basket at her door."),
        "the interrupted reply's text is incomplete",
    )
    result.check(
        session.reply(correction["turn"]) == "You said: " + correction["text"],
        f"the correction's reply is {session.reply(correction['turn'])!r}",
    )
    returned = session.audible(silent, answered)
    result.check(not returned, f"{len(returned)} audible blocks of the interrupted reply before the correction's")
    result.check(answered - silent >= 8000, f"only {answered - silent:.0f} ms of silence were observed")
    quiet_from = session.now()
    session.sleep(8)
    audible = session.audible(quiet_from, session.now())
    result.check(not audible, f"{len(audible)} audible blocks after the correction's reply")
    late = [
        m
        for m in session.messages("segment.start")
        if m["data"]["turn"] == story["turn"] and m["at"] > correction["at"]
    ]
    result.check(not late, f"the interrupted reply was spoken again: {late}")
    measurements = result.measurements
    measurements.update(duck_evidence(session, onset, answered))
    measurements["story sent to end of its text, ms"] = round(story_end - story["at"])
    measurements["interrupted reply grew after the correction, characters"] = grown
    measurements["silence while the correction waited, ms"] = round(answered - silent)
    measurements["WAIT FOR QUEUED REPLY: correction submitted to its first text, ms"] = round(
        text_started - correction["at"]
    )
    measurements["correction submitted to end of the story's text, ms"] = round(story_end - correction["at"])
    measurements["end of the story's text to correction's first text, ms"] = round(text_started - story_end)
    measurements["end of the story's text to correction's first audible output, ms"] = round(output[0][0] - story_end)
    measurements["correction submitted to its first audible output, ms"] = round(output[0][0] - correction["at"])
    result.check(len(session.turns()) == 2, f"turns: {[t['text'] for t in session.turns()]}")
    shown = session.page.locator("#conversation li").first.inner_text()
    result.check(session.reply(story["turn"]) in shown, "the interrupted reply's text is not shown")
    result.measurements["panel"] = session.panel()
    speech_end = max(b[1] for b in session.blocks("microphone") if b[2] > MICROPHONE_LOUD and b[0] < correction["at"])
    result.measurements["end of speech to submitted turn, ms"] = round(correction["at"] - speech_end)
    check_panel_turn(session, correction["at"] - speech_end)
    result.check(result.measurements["panel"]["interruption"] != "–", "the panel shows no interruption")
    check_no_errors(session)
    session.screenshots("interruption")
    session.stop()


def noise(session: Session) -> None:
    result = session.result
    _story, onset = story_then_sound(session)
    session.wait("check.received.some((m) => m.type === 'playback.resume')", "playback.resume", 15)
    duck = duck_change(session, onset)
    ducked = duck["at"]
    session.wait(
        f"check.gainChanges.some((change) => change.at >= {ducked} && change.value === 1)",
        "playback returned to full volume",
        5,
    )
    restored = restored_at(session, ducked)
    resumes = [m for m in session.messages("playback.resume") if m["at"] >= ducked]
    if not resumes:
        raise CheckFailed("no playback.resume after the duck")
    final_resume = resumes[-1]["at"]
    result.check(
        restored >= final_resume,
        f"playback returned to full volume {final_resume - restored:.0f} ms before the final playback.resume",
    )
    session.wait_audible(final_resume, 5)
    interrupted = [m["data"]["segment"] for m in session.messages("segment.start") if m["at"] < resume]
    finished_segments = (
        "check.sent.filter((m) => m.type === 'playback.progress' && m.data.finished).map((m) => m.data.segment)"
    )
    # One segment may be playing and another queued behind it.
    session.wait(
        f"{json.dumps(interrupted)}.every((s) => {finished_segments}.includes(s))", "end of those segments", 20
    )
    loud = [b for b in session.blocks("microphone") if b[2] > MICROPHONE_LOUD]
    sound_end = loud[-1][1]
    during = session.audible(ducked, restored)
    result.check(bool(during), "output was silent while ducked")
    result.check(duck["value"] == DUCKED_GAIN, f"playback was ducked to gain {duck['value']}")
    result.measurements["noise length seen by the page, ms"] = round(sound_end - onset)
    result.measurements["noise onset to ducked output, ms"] = round(ducked - onset)
    result.measurements["end of noise to full volume again, ms"] = round(restored - sound_end)
    result.check(ducked - onset < 1000, f"output stayed at full volume {ducked - onset:.0f} ms after the noise started")
    result.check(not session.messages("playback.cancel"), "the noise cancelled playback")
    result.check(len(session.turns()) == 1, f"turns: {[t['text'] for t in session.turns()]}")
    result.measurements["segments begun before the duck ended, all finished"] = str(interrupted)
    result.check(not session.messages("error"), f"errors: {session.errors()}")
    result.measurements["panel"] = session.panel()
    result.check(result.measurements["panel"]["interruption"] != "–", "the panel shows no interruption")
    check_no_errors(session)
    session.stop()


def assistant_failure(session: Session) -> None:
    session.start()
    session.listen()
    session.say("Please fail now.")
    turn = session.wait_turn(1)
    session.wait("document.querySelectorAll('#errors li').length > 0", "error on the page")
    errors = session.errors()
    session.result.measurements["errors shown"] = errors
    expected = "Assistant: The reply failed. Your message may or may not have been acted on, and it was not sent again."
    session.result.check(errors == [expected], f"errors: {errors}")
    session.result.check(session.reply(turn["turn"]).startswith("This is a demonstration"), "no partial reply")
    session.say("Are you still there?")
    check_echo(session, session.wait_turn(2), "You said: ")
    session.screenshots("assistant_failure")
    session.stop()


def rejected_key(session: Session) -> None:
    session.start()
    session.wait(
        "document.getElementById('microphone').textContent === 'Microphone off' "
        "&& document.querySelectorAll('#errors li').length > 0",
        "recognition error",
        20,
    )
    session.wait(
        "check.tracks.length > 0 && check.tracks.every((t) => t.readyState === 'ended')", "release of the microphone", 5
    )
    session.say("Hello from the keyboard.")
    turn = session.wait_turn(1)
    session.wait("check.received.some((m) => m.type === 'reply.end')", "reply end")
    session.wait("document.querySelectorAll('#errors li').length > 1", "voice error", 30)
    errors = session.errors()
    session.result.measurements["errors shown"] = errors
    session.result.check(
        sorted(errors)
        == [
            "Speech recognition: Speech recognition stopped. Restart the session to use the microphone again.",
            "Voice: Speech output failed. The reply is shown as text.",
        ],
        f"errors: {errors}",
    )
    session.result.check(session.reply(turn["turn"]) == "You said: Hello from the keyboard.", "reply text is missing")
    session.result.check(not session.audible(0, 1e12), "there was audible output")
    session.result.check(REJECTED_KEY not in session.page.content(), "the key is on the page")
    session.screenshots("rejected_key")
    session.stop()


def stop_during_reply(session: Session) -> None:
    session.start()
    session.listen()
    session.say("Tell me a story.")
    session.wait_audible(seconds=15)
    session.sleep(3)
    pressed = session.now()
    session.result.check(bool(session.audible(pressed - 500, pressed)), "the reply was not audible at Stop")
    session.stop()
    received = session.evaluate("check.received.length")
    session.sleep(3)
    heard = session.audible(pressed, 1e12)
    silent = heard[-1][1] if heard else pressed
    session.result.measurements["Stop to silent output, ms"] = round(silent - pressed)
    session.result.check(silent - pressed < 500, f"output continued {silent - pressed:.0f} ms after Stop")
    session.result.check(session.evaluate("check.received.length") == received, "messages arrived after Stop")
    check_no_errors(session)


def reconnect(session: Session) -> None:
    session.start()
    session.listen()
    session.say("First session.")
    check_echo(session, session.wait_turn(1), "You said: ")
    session.stop()
    session.evaluate(
        "check.received.length = check.sent.length = check.microphone.length = 0;"
        "check.earlierOutputTaps.push(...check.outputTaps.splice(0))"
    )
    session.start()
    session.wait("check.streams.length === 2 && check.microphone.length > 0", "second microphone stream", 15)
    turn = session.wait_turn(1, 40)
    session.wait_audible(turn["at"])
    check_echo(session, turn, "You said: ")
    check_transcript(session.result, turn, SAMPLES["english"][1])
    session.result.check(turn["turn"] == 1, f"the second session started at turn {turn['turn']}")
    session.result.check(
        session.page.locator("#conversation li").count() == 1, "the first conversation was not cleared"
    )
    measure_reply_delay(session, turn)
    check_no_errors(session)
    session.stop()


@dataclass
class Scenario:
    run: Callable[[Session], None]
    sounds: Callable[[], list[tuple[float, array.array]]] = list
    key: str | None = None
    required_log_lines: tuple[str, ...] = ()


def stretched_pause(name: str) -> list[tuple[float, array.array]]:
    """One sentence, spoken as one, with its longest silence made 0.7 s long."""
    samples = speech(name)
    quiet, longest, end = 0, 0, 0
    for index, sample in enumerate(samples):
        quiet = quiet + 1 if abs(sample) <= 500 else 0
        if quiet > longest:
            longest, end = quiet, index + 1
    stretched = samples[: end - longest] + array.array("h", [0]) * int(0.7 * WAVE_RATE) + samples[end:]
    return [(2, stretched)]


def pause_fragments(session: Session) -> None:
    spoken_turn(session, f"{SAMPLES['pause_first'][1]} {SAMPLES['pause_second'][1]}", "You said: ", "")


def pause_fragment_sounds() -> list[tuple[float, array.array]]:
    first = speech("pause_first")
    return [(2, first), (2 + len(first) / WAVE_RATE + 0.7, speech("pause_second"))]


SCENARIOS: dict[str, Scenario] = {
    "typed": Scenario(typed),
    "english": Scenario(english, lambda: [(2, speech("english"))]),
    "greek": Scenario(greek, lambda: [(2, speech("greek"))]),
    "mixed": Scenario(mixed, lambda: [(2, speech("mixed"))]),
    "pause": Scenario(pause, lambda: stretched_pause("pause_sentence")),
    "pause_unfinished": Scenario(pause_unfinished, lambda: stretched_pause("pause_unfinished")),
    "pause_fragments": Scenario(pause_fragments, pause_fragment_sounds),
    "interruption": Scenario(interruption, lambda: [(BREAK_IN_SECONDS, speech("interruption"))]),
    "noise": Scenario(noise, lambda: [(BREAK_IN_SECONDS, bursts())]),
    "assistant_failure": Scenario(assistant_failure),
    "rejected_key": Scenario(
        rejected_key,
        key=REJECTED_KEY,
        # Without these, an unreachable Soniox would look like a rejected key.
        required_log_lines=("recognizer: soniox error 401", "synthesizer: soniox error 401"),
    ),
    "stop_during_reply": Scenario(stop_during_reply),
    "reconnect": Scenario(reconnect, lambda: [(5, speech("english"))]),
}


def run_scenario(playwright: Playwright, executable: Path, name: str) -> Result:
    scenario = SCENARIOS[name]
    result = Result(name)
    sound = OUTPUT / f"{name}.wav"
    scenario_sound(sound, scenario.sounds())
    key = scenario.key or os.environ["SONIOX_API_KEY"]
    with server(executable, name, key) as origin:
        try:
            with browser_session(playwright, origin, sound, result) as session:
                scenario.run(session)
        except CheckFailed as failure:
            result.failures.append(str(failure))
    log = (OUTPUT / f"{name}-server.log").read_text()
    leaked = os.environ["SONIOX_API_KEY"] in log or key in log
    result.check(not leaked, "a key is in the server log")
    result.check(" session: " not in log, "the server logged a session failure")
    for line in scenario.required_log_lines:
        result.check(line in log, f"the server did not log {line!r}")
    if not leaked:
        result.measurements["server log lines about failures"] = [
            line[20:]
            for line in log.splitlines()
            if "demo mode" not in line
            and " open " not in line
            and not line[20:].startswith(("turn ", "synthesis:"))
        ]
    return result


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("scenarios", nargs="*", metavar="scenario", help=", ".join(SCENARIOS))
    parser.add_argument("--list", action="store_true", help="list the scenarios and exit")
    arguments = parser.parse_args()
    if arguments.list:
        print("\n".join(SCENARIOS))
        return 0
    unknown = set(arguments.scenarios) - set(SCENARIOS)
    if unknown:
        parser.error(f"unknown scenarios: {', '.join(sorted(unknown))}")
    missing = [n for n in ("SONIOX_API_KEY", "SONIOX_VOICE", "SONIOX_REGION") if n not in os.environ]
    if missing:
        parser.error(f"set {', '.join(missing)} in the environment")
    # It becomes part of the host name that the key is sent to.
    if os.environ["SONIOX_REGION"] not in ("", "eu", "jp", "in"):
        parser.error("SONIOX_REGION must be eu, jp, in or empty for the US")
    if os.environ["SONIOX_VOICE"] == SPEAKER_VOICE:
        parser.error(f"SONIOX_VOICE must differ from the simulated speaker's voice, {SPEAKER_VOICE}")

    # So that the browser and server are also stopped when the script is told to.
    signal.signal(signal.SIGTERM, lambda number, frame: sys.exit(128 + number))
    OUTPUT.mkdir(exist_ok=True)
    executable = build_server()
    results = []
    with sync_playwright() as playwright:
        for name in arguments.scenarios or SCENARIOS:
            result = run_scenario(playwright, executable, name)
            results.append(result)
            print(f"{'FAIL' if result.failures else 'pass'}  {name}")
            for label, value in result.measurements.items():
                print(f"      {label}: {value}")
            for failure in result.failures:
                print(f"      FAILURE: {failure}")
            sys.stdout.flush()
    (OUTPUT / "results.json").write_text(json.dumps([vars(result) for result in results], indent=2, ensure_ascii=False))
    print(f"{sum(not r.failures for r in results)} of {len(results)} passed; output in {OUTPUT}")
    return 1 if any(result.failures for result in results) else 0


if __name__ == "__main__":
    sys.exit(main())
