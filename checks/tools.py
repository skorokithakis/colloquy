#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = ["playwright==1.59.0"]
# ///
"""Check browser tool exchange and login against the real demo server.

    checks/tools.py

Builds the test-only server harness under checks/testserver, starts it with a
test token, logs in through the real server, and drives the page in Chromium
with a synthetic microphone. The harness uses the real demo responder and local
fake speech services, so no Soniox, Stavrobot or live microphone is contacted.
It also checks an interleaved-turn UI case with a simulated session WebSocket.
Needs Go and Chromium:

    uv run --with playwright==1.59.0 playwright install chromium

Output, including screenshots, goes to checks/output, which is ignored by git.
"""

import contextlib
import http.client
import json
import os
import socket
import subprocess
import sys
import time
import urllib.request
import wave
from collections.abc import Callable, Iterator
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from playwright.sync_api import Browser, ConsoleMessage, Playwright, WebSocketRoute, sync_playwright

CHECKS = Path(__file__).resolve().parent
REPOSITORY = CHECKS.parent
OUTPUT = CHECKS / "output"
TOKEN = "local-browser-check-token-0123456789abcdef"
SILENT_SECONDS = 120
SILENT_RATE = 48000
VIEWPORTS = {"desktop": (1280, 800), "tablet": (768, 1024), "phone": (390, 844)}


class CheckFailed(Exception):
    """A scenario cannot continue."""


@dataclass
class Result:
    failures: list[str] = field(default_factory=list)

    def check(self, passed: bool, failure: str) -> None:
        if not passed:
            self.failures.append(failure)


def clean_environment() -> dict[str, str]:
    return {
        name: value
        for name, value in os.environ.items()
        if not name.startswith(("STAVROBOT_", "SONIOX_", "SYMPHONY_", "COLLOQUY_"))
    }


def build_harness() -> Path:
    OUTPUT.mkdir(exist_ok=True)
    executable = OUTPUT / "colloquy-tools-harness"
    subprocess.run(
        ["go", "build", "-o", str(executable), "./checks/testserver"],
        cwd=REPOSITORY,
        env=clean_environment(),
        check=True,
    )
    return executable


def write_silence(path: Path) -> None:
    with wave.open(str(path), "wb") as file:
        file.setnchannels(1)
        file.setsampwidth(2)
        file.setframerate(SILENT_RATE)
        file.writeframes(bytes(SILENT_RATE * SILENT_SECONDS * 2))


@contextlib.contextmanager
def server(executable: Path) -> Iterator[str]:
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        address = f"127.0.0.1:{probe.getsockname()[1]}"
    environment = {
        "PATH": os.environ["PATH"],
        "HOME": os.environ["HOME"],
        "SONIOX_API_KEY": "local-browser-check-key",
        "SONIOX_VOICE": "local-browser-check-voice",
        "COLLOQUY_ADDRESS": address,
        "COLLOQUY_TOKEN": TOKEN,
    }
    log = OUTPUT / "tools-server.log"
    with log.open("wb") as file:
        process = subprocess.Popen([str(executable)], env=environment, stdout=file, stderr=file)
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
            yield f"http://{address}"
        finally:
            process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()


class InterleavedSession:
    """Sends tool calls for an earlier turn after a later turn was submitted."""

    def __init__(self, route: WebSocketRoute, result: Result) -> None:
        self.route = route
        self.result = result
        self.messages: list[dict[str, Any]] = []
        self.results: list[list[dict[str, Any]]] = []
        self.pending: list[str] | None = None
        route.on_message(self.receive)
        self.send("session.ready", {})

    def send(self, kind: str, data: dict[str, Any]) -> None:
        self.route.send(json.dumps({"type": kind, "data": data}))

    def receive(self, message: str | bytes) -> None:
        if not isinstance(message, str):
            return
        decoded = json.loads(message)
        self.messages.append(decoded)
        kind = decoded["type"]
        if kind == "input.text":
            text = decoded["data"]["text"]
            if text == "first":
                self.send("turn.submitted", {"turn": 1, "text": "first", "source": "typed"})
            elif text == "second":
                self.send("turn.submitted", {"turn": 2, "text": "second", "source": "typed"})
                calls = [
                    {"id": "call_1", "name": "get_current_time", "arguments": "{}"},
                    {"id": "call_2", "name": "get_window_size", "arguments": "{}"},
                ]
                self.pending = [call["id"] for call in calls]
                self.send("tool.calls", {"turn": 1, "calls": calls})
                self.send("reply.end", {"turn": 1})
        elif kind == "tool.results":
            results = decoded["data"]["results"]
            self.results.append(results)
            actual = [result["id"] for result in results]
            self.result.check(actual == self.pending, f"interleaved tool result ids: {actual}")
            self.pending = None


def wait_until(page: Any, condition: Callable[[], bool], description: str, seconds: float = 15) -> None:
    deadline = time.monotonic() + seconds
    while not condition():
        if time.monotonic() > deadline:
            raise CheckFailed(f"no {description} within {seconds:g} s")
        page.wait_for_timeout(50)


def conversation(page: Any) -> list[dict[str, Any]]:
    return page.evaluate(
        """() => Array.from(document.querySelectorAll("#conversation > li")).map((item) => ({
          speech: Array.from(item.querySelectorAll(":scope > .speaker")).map((label) => ({
            speaker: label.textContent,
            text: label.nextElementSibling?.textContent ?? "",
          })),
          tools: Array.from(item.querySelectorAll(".tool-line")).map((line) => ({
            name: line.querySelector(".tool-name")?.textContent ?? "",
            result: line.querySelector(".tool-result")?.textContent ?? "",
          })),
        }))"""
    )


def send_message(page: Any, text: str) -> None:
    page.get_by_role("textbox", name="Message").fill(text)
    page.get_by_role("button", name="Send").click()


def synthesized_texts(origin: str) -> list[str]:
    with urllib.request.urlopen(origin + "/__synthesized", timeout=5) as response:
        return json.load(response)


def check_transcript_endpoint(origin: str, result: Result) -> None:
    host, port = origin.removeprefix("http://").split(":")
    connection = http.client.HTTPConnection(host, int(port), timeout=5)
    try:
        connection.request("GET", "/__synthesized", headers={"Host": "example.invalid"})
        response = connection.getresponse()
        response.read()
        result.check(
            response.status == 421,
            f"speech transcript endpoint accepted another Host: {response.status}",
        )
    finally:
        connection.close()


def check_time_result(page: Any, result: Result, value: str) -> None:
    valid = page.evaluate(
        """(value) => {
          const match = /^(\\d{4})-(\\d{2})-(\\d{2}) (\\d{2}):(\\d{2}):(\\d{2}) \\((.+)\\)$/.exec(value);
          if (!match) return false;
          const [, year, month, day, hour, minute, second, zone] = match;
          const moment = new Date(
            Number(year), Number(month) - 1, Number(day),
            Number(hour), Number(minute), Number(second),
          );
          return zone === Intl.DateTimeFormat().resolvedOptions().timeZone
            && Math.abs(moment.getTime() - Date.now()) < 5000;
        }""",
        value,
    )
    result.check(bool(valid), f"get_current_time result is not the local date, time and time zone: {value!r}")


def check_login(page: Any, context: Any, origin: str, result: Result) -> None:
    page.goto(origin)
    result.check(page.locator("#login").count() == 1, "the token form is not shown")
    page.get_by_label("Token").fill("wrong-token")
    page.get_by_role("button", name="Log in").click()
    page.locator("#login-error").wait_for()
    result.check(page.locator("#login-error").inner_text() == "Incorrect token.", "wrong token did not show the alert")
    result.check(
        not any(cookie["name"] == "colloquy_session" for cookie in context.cookies()),
        "a wrong token set a session cookie",
    )
    page.get_by_label("Token").fill(TOKEN)
    page.get_by_role("button", name="Log in").click()
    page.get_by_role("button", name="Start").wait_for()
    result.check(page.url == origin + "/", f"login ended at {page.url!r}")
    result.check(TOKEN not in page.url and TOKEN not in page.content(), "the token leaked into the page")
    cookie = next((cookie for cookie in context.cookies() if cookie["name"] == "colloquy_session"), None)
    result.check(cookie is not None, "login did not set the session cookie")
    if cookie is not None:
        result.check(cookie["httpOnly"], "the session cookie is not HttpOnly")
        result.check(cookie["sameSite"] == "Strict", f"session cookie SameSite is {cookie['sameSite']!r}")
        result.check(cookie["path"] == "/", f"session cookie path is {cookie['path']!r}")
        result.check(not cookie["secure"], "the session cookie is Secure on HTTP")
        result.check(cookie["value"] != TOKEN, "the cookie holds the raw token")


def run_real_demo(page: Any, context: Any, origin: str, result: Result, console: Callable[[ConsoleMessage], None]) -> None:
    check_login(page, context, origin, result)
    page.on("console", console)
    page.get_by_role("button", name="Start").click()
    wait_until(page, lambda: page.locator("#connection").inner_text() == "Connected", "connected session")
    wait_until(page, lambda: page.locator("#message").is_enabled(), "enabled message input")

    send_message(page, "tool get_current_time")
    wait_until(
        page,
        lambda: len(conversation(page)) >= 1 and len(conversation(page)[0]["tools"]) == 1,
        "current time tool result",
    )
    time_result = conversation(page)[0]["tools"][0]["result"]
    check_time_result(page, result, time_result)
    wait_until(
        page,
        lambda: conversation(page)
        == [
            {
                "speech": [{"speaker": "You", "text": "tool get_current_time"}],
                "tools": [{"name": "get_current_time", "result": time_result}],
            },
            {"speech": [{"speaker": "Assistant", "text": time_result}], "tools": []},
        ],
        "current time echo",
    )

    page.set_viewport_size({"width": 390, "height": 844})
    size_result = page.evaluate("`${window.innerWidth}x${window.innerHeight}`")
    send_message(page, "tool get_window_size")
    wait_until(
        page,
        lambda: len(conversation(page)) >= 3 and len(conversation(page)[2]["tools"]) == 1,
        "window size tool result",
    )
    window_result = conversation(page)[2]["tools"][0]["result"]
    result.check(window_result == size_result == "390x844", f"window size result: {window_result!r}")
    wait_until(
        page,
        lambda: conversation(page)
        == [
            {
                "speech": [{"speaker": "You", "text": "tool get_current_time"}],
                "tools": [{"name": "get_current_time", "result": time_result}],
            },
            {"speech": [{"speaker": "Assistant", "text": time_result}], "tools": []},
            {
                "speech": [{"speaker": "You", "text": "tool get_window_size"}],
                "tools": [{"name": "get_window_size", "result": window_result}],
            },
            {"speech": [{"speaker": "Assistant", "text": window_result}], "tools": []},
        ],
        "window size echo",
    )

    send_message(page, "hello")
    wait_until(
        page,
        lambda: conversation(page)
        == [
            {
                "speech": [{"speaker": "You", "text": "tool get_current_time"}],
                "tools": [{"name": "get_current_time", "result": time_result}],
            },
            {"speech": [{"speaker": "Assistant", "text": time_result}], "tools": []},
            {
                "speech": [{"speaker": "You", "text": "tool get_window_size"}],
                "tools": [{"name": "get_window_size", "result": window_result}],
            },
            {"speech": [{"speaker": "Assistant", "text": window_result}], "tools": []},
            {
                "speech": [{"speaker": "You", "text": "hello"}, {"speaker": "Assistant", "text": "You said: hello"}],
                "tools": [],
            },
        ],
        "normal conversation",
    )

    check_transcript_endpoint(origin, result)
    expected_speech = [time_result, window_result, "You said: hello"]
    wait_until(page, lambda: synthesized_texts(origin) == expected_speech, "synthesized assistant echoes")
    spoken = synthesized_texts(origin)
    result.check(spoken == expected_speech, f"synthesized texts: {spoken}")
    joined = "\n".join(spoken)
    for raw in ("get_current_time", "get_window_size", "tool "):
        result.check(raw not in joined, f"raw tool call synthesized: {joined!r}")

    for size, (width, height) in VIEWPORTS.items():
        page.set_viewport_size({"width": width, "height": height})
        page.screenshot(path=OUTPUT / f"tools-{size}.png", full_page=True)
        overflow = page.evaluate("document.documentElement.scrollWidth - document.documentElement.clientWidth")
        result.check(overflow <= 0, f"{size} page scrolls sideways by {overflow} px")

    page.get_by_role("button", name="Stop").click()
    wait_until(page, lambda: page.get_by_role("button", name="Start").is_visible(), "stopped session")


def run_interleaved(page: Any, origin: str, result: Result) -> None:
    session: InterleavedSession | None = None

    def route_socket(route: WebSocketRoute) -> None:
        nonlocal session
        session = InterleavedSession(route, result)

    # Playwright only applies WebSocket routes to navigations that start after
    # the route is registered.
    page.route_web_socket("**/session", route_socket)
    page.goto(origin)
    page.get_by_role("button", name="Start").click()
    wait_until(page, lambda: session is not None, "interleaved session WebSocket")
    wait_until(page, lambda: page.locator("#message").is_enabled(), "interleaved message input")

    send_message(page, "first")
    wait_until(page, lambda: len(conversation(page)) == 1, "first interleaved turn")
    send_message(page, "second")
    wait_until(
        page,
        lambda: len(session.results) == 1 and len(conversation(page)) == 2,
        "interleaved tool results",
    )
    entries = conversation(page)
    result.check(len(session.results[0]) == 2, f"interleaved batch results: {session.results}")
    result.check(
        entries[0]["speech"] == [{"speaker": "You", "text": "first"}]
        and [tool["name"] for tool in entries[0]["tools"]] == ["get_current_time", "get_window_size"],
        f"first turn with interleaved tool entry: {entries[0]}",
    )
    result.check(
        entries[1]["speech"] == [{"speaker": "You", "text": "second"}] and not entries[1]["tools"],
        f"second turn: {entries[1]}",
    )
    result.check(session.messages[0]["type"] == "tools.declare", "tools were not declared first")
    page.get_by_role("button", name="Stop").click()
    wait_until(page, lambda: page.get_by_role("button", name="Start").is_visible(), "stopped interleaved session")


def run_scenario(playwright: Playwright, executable: Path) -> Result:
    result = Result()
    sound = OUTPUT / "tools-silence.wav"
    write_silence(sound)
    with server(executable) as origin:
        browser: Browser = playwright.chromium.launch(
            channel="chromium",
            args=["--use-fake-device-for-media-stream", f"--use-file-for-fake-audio-capture={sound}%noloop"],
            env=clean_environment(),
        )
        try:
            context = browser.new_context(viewport={"width": 1280, "height": 800})
            context.grant_permissions(["microphone"], origin=origin)
            context.add_init_script(
                """window.__cspViolations = [];
                document.addEventListener("securitypolicyviolation", (event) => {
                  window.__cspViolations.push(`${event.violatedDirective} ${event.blockedURI}`);
                });"""
            )
            page = context.new_page()
            problems: list[str] = []

            def console(message: ConsoleMessage) -> None:
                if message.type == "error":
                    problems.append(f"console error: {message.text} ({message.location['url']})")

            page.on("pageerror", lambda error: problems.append(f"page error: {error.message}"))
            run_real_demo(page, context, origin, result, console)

            interleaved = context.new_page()
            interleaved.on("pageerror", lambda error: problems.append(f"page error: {error.message}"))
            interleaved.on("console", console)
            run_interleaved(interleaved, origin, result)

            errors = interleaved.locator("#errors li").all_inner_texts()
            result.check(not errors, f"page errors: {errors}")
            result.failures.extend(problems)
            for watched in (page, interleaved):
                result.failures.extend(
                    f"content security policy violation: {violation}"
                    for violation in watched.evaluate("window.__cspViolations")
                )
        finally:
            browser.close()
    log = (OUTPUT / "tools-server.log").read_text()
    result.check(TOKEN not in log, "the token is in the server log")
    result.check(" session: " not in log, "the server logged a session failure")
    return result


def main() -> int:
    OUTPUT.mkdir(exist_ok=True)
    executable = build_harness()
    try:
        with sync_playwright() as playwright:
            result = run_scenario(playwright, executable)
    except CheckFailed as failure:
        print("FAIL")
        print(f"      FAILURE: {failure}")
        return 1
    print("FAIL" if result.failures else "pass")
    for failure in result.failures:
        print(f"      FAILURE: {failure}")
    print(f"screenshots in {OUTPUT}")
    return 1 if result.failures else 0


if __name__ == "__main__":
    sys.exit(main())
