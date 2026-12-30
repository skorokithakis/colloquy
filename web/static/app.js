// @ts-check
import {openMicrophone} from "./microphone.js";
import {Playback} from "./playback.js";
import {SpeechDetector} from "./speech-detector.js";

/**
 * @typedef {{type: "session.ready"}
 *   | {type: "transcript", data: {stable: string, provisional: string}}
 *   | {type: "turn.submitted", data: {turn: number, text: string, source: "speech" | "typed" | "tool"}}
 *   | {type: "reply.delta", data: {turn: number, text: string}}
 *   | {type: "tool.calls", data: {turn: number, calls: Array<{id: string, name: string, arguments: string}>}}
 *   | {type: "reply.end", data: {turn: number}}
 *   | {type: "reply.spoken", data: {turn: number}}
 *   | {type: "segment.start", data: {turn: number, segment: number, text: string}}
 *   | {type: "segment.end", data: {segment: number}}
 *   | {type: "playback.resume"}
 *   | {type: "playback.cancel", data: {throughSegment: number}}
 *   | {type: "error", data: {component: keyof typeof COMPONENTS, message: string}}} ServerMessage
 * @typedef {{submitted: number, reply: HTMLElement | null, element: HTMLElement | null, heardText: boolean, heardAudio: boolean}} Turn
 */

const TOOLS = [
  {
    type: "function",
    function: {
      name: "get_current_time",
      description: "Get the local date, time and time zone.",
      parameters: {type: "object", properties: {}, additionalProperties: false},
    },
  },
  {
    type: "function",
    function: {
      name: "get_window_size",
      description: "Get the viewport width and height in pixels.",
      parameters: {type: "object", properties: {}, additionalProperties: false},
    },
  },
  {
    type: "function",
    function: {
      name: "hang_up",
      description: "End the voice call. Say any goodbye in the same reply before calling it; the call ends after that reply has been spoken.",
      parameters: {type: "object", properties: {}, additionalProperties: false},
    },
  },
];

const COMPONENTS = {
  recognizer: "Speech recognition",
  synthesizer: "Voice",
  responder: "Assistant",
  session: "Session",
};
const NORMAL_CLOSURE = 1000;
const TRY_AGAIN_LATER = 1013;

/**
 * @template {HTMLElement} T
 * @param {string} id
 * @param {new () => T} type
 * @returns {T}
 */
function find(id, type) {
  const found = document.getElementById(id);
  if (!(found instanceof type)) throw new Error(`missing element ${id}`);
  return found;
}

const view = {
  toggle: find("toggle", HTMLButtonElement),
  connection: find("connection", HTMLElement),
  microphone: find("microphone", HTMLElement),
  errors: find("errors", HTMLUListElement),
  conversation: find("conversation", HTMLOListElement),
  transcript: find("transcript", HTMLElement),
  stable: find("stable", HTMLElement),
  provisional: find("provisional", HTMLElement),
  composer: find("composer", HTMLFormElement),
  message: find("message", HTMLInputElement),
  send: find("send", HTMLButtonElement),
  timing: {
    turn: find("timing-turn", HTMLElement),
    text: find("timing-text", HTMLElement),
    audio: find("timing-audio", HTMLElement),
    interruption: find("timing-interruption", HTMLElement),
  },
};

/** @param {string} text */
function showError(text) {
  const item = document.createElement("li");
  item.textContent = text;
  view.errors.append(item);
}

/**
 * @param {HTMLElement} target
 * @param {number} since
 */
function showElapsed(target, since) {
  target.textContent = `${Math.round(performance.now() - since)} ms`;
}

/**
 * @param {HTMLElement} parent
 * @param {string} speaker
 * @returns {HTMLParagraphElement} The paragraph for what the speaker said.
 */
function addSpeech(parent, speaker) {
  const label = document.createElement("p");
  label.className = "speaker";
  label.textContent = speaker;
  const text = document.createElement("p");
  parent.append(label, text);
  return text;
}

/**
 * The live transcript and the composer sit below the conversation, so scrolling
 * to the newest turn alone would leave them off screen during a long reply. We
 * keep the composer in view, not the page bottom, because the Timing panel below
 * it can be taller than a phone screen. We follow only if the composer was on
 * screen just before the change, so scrolling up to reread a reply is not undone
 * by the next delta. The check runs before each change rather than in a scroll
 * listener, because a delta can arrive before the browser fires the scroll event.
 *
 * @param {() => void} change
 */
function followComposer(change) {
  const bottom = view.composer.getBoundingClientRect().bottom;
  const following = bottom >= 0 && bottom <= window.innerHeight + 50;
  change();
  if (following) view.composer.scrollIntoView({block: "nearest"});
}

/** @param {boolean} ready */
function setInputEnabled(ready) {
  view.message.disabled = !ready;
  view.send.disabled = !ready;
}

/**
 * @param {string} argumentsText
 * @returns {boolean}
 */
function hasNoArguments(argumentsText) {
  let parsed;
  try {
    parsed = JSON.parse(argumentsText);
  } catch {
    return false;
  }
  return parsed !== null && typeof parsed === "object" && !Array.isArray(parsed) && Object.keys(parsed).length === 0;
}

/** @returns {string} */
function currentTime() {
  const now = new Date();
  const pad = (number) => String(number).padStart(2, "0");
  const date = `${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())}`;
  const time = `${pad(now.getHours())}:${pad(now.getMinutes())}:${pad(now.getSeconds())}`;
  const timeZone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  return `${date} ${time} (${timeZone})`;
}

/**
 * Only the declared no-argument functions may run; anything else is reported
 * as a result so that the pending batch is still answered.
 *
 * @param {{name: string, arguments: string}} call
 * @returns {string}
 */
function runTool({name, arguments: argumentsText}) {
  switch (name) {
    case "get_current_time":
      if (!hasNoArguments(argumentsText)) return "Invalid arguments.";
      return currentTime();
    case "get_window_size":
      if (!hasNoArguments(argumentsText)) return "Invalid arguments.";
      return `${window.innerWidth}x${window.innerHeight}`;
    case "hang_up":
      if (!hasNoArguments(argumentsText)) return "Invalid arguments.";
      return "Call ended.";
    default:
      return "Unsupported tool.";
  }
}

/** @param {{name: string, arguments: string}} call */
function isHangUp({name, arguments: argumentsText}) {
  return name === "hang_up" && hasNoArguments(argumentsText);
}

/**
 * @param {string} stable
 * @param {string} provisional
 */
function showTranscript(stable, provisional) {
  followComposer(() => {
    view.stable.textContent = stable;
    view.provisional.textContent = provisional;
    view.transcript.hidden = !stable && !provisional;
  });
}

class Session {
  #socket;
  #playback;
  #abort = new AbortController();
  /** Aborted to release the microphone while the session carries on. */
  #capture = new AbortController();
  #detector = new SpeechDetector();
  /** @type {Map<number, Turn>} */
  #turns = new Map();
  /** @type {Map<number, number>} Segment identifier to turn identifier. */
  #segmentTurns = new Map();
  /** @type {number | null} When speech was last heard and not yet submitted as a turn. */
  #lastSpeech = null;
  /** @type {number | null} */
  #interrupted = null;
  /** @type {number | null} The turn whose `reply.spoken` stops the session after a `hang_up` call. */
  #hangUpTurn = null;
  #onClosed;

  /** @param {() => void} onClosed */
  constructor(onClosed) {
    this.#onClosed = onClosed;
    this.#playback = new Playback((progress) => this.#send("playback.progress", progress));
    this.#socket = new WebSocket("/session");
    this.#socket.binaryType = "arraybuffer";
    const {signal} = this.#abort;
    this.#socket.addEventListener("message", ({data}) => {
      if (signal.aborted) return;
      if (typeof data === "string") this.#receive(JSON.parse(data));
      else this.#receiveAudio(data);
    }, {signal});
    this.#socket.addEventListener("close", ({code}) => {
      showError(code === TRY_AGAIN_LATER
        ? "Session: another session is already active."
        : "Session: the connection closed.");
      this.stop();
    }, {signal});
  }

  stop() {
    this.#abort.abort();
    this.#socket.close(NORMAL_CLOSURE);
    this.#playback.close();
    setInputEnabled(false);
    showTranscript("", "");
    view.connection.textContent = "Not connected";
    view.microphone.textContent = "Microphone off";
    this.#onClosed();
  }

  /** @param {string} text */
  sendText(text) {
    this.#send("input.text", {text});
  }

  /**
   * @param {string} type
   * @param {object} [data]
   */
  #send(type, data) {
    if (this.#socket.readyState === WebSocket.OPEN) {
      this.#socket.send(JSON.stringify({type, data}));
    }
  }

  async #listen() {
    view.microphone.textContent = "Starting microphone…";
    const signal = AbortSignal.any([this.#abort.signal, this.#capture.signal]);
    try {
      await openMicrophone(signal, (frame) => this.#hear(frame), () => this.#loseMicrophone("disconnected"));
    } catch (error) {
      if (!signal.aborted) this.#loseMicrophone(error instanceof Error ? error.message : String(error));
      return;
    }
    if (!signal.aborted) view.microphone.textContent = "Listening";
  }

  /** @param {string} reason */
  #loseMicrophone(reason) {
    if (this.#capture.signal.aborted) return;
    this.#releaseMicrophone();
    view.microphone.textContent = "Microphone unavailable";
    showError(`Microphone unavailable (${reason}). You can still type.`);
  }

  #releaseMicrophone() {
    this.#capture.abort();
    if (this.#detector.speaking) this.#send("speech.ended");
  }

  /** @param {ArrayBuffer} frame */
  #hear(frame) {
    const change = this.#detector.process(new Int16Array(frame));
    if (this.#detector.speaking && this.#detector.loud) this.#lastSpeech = performance.now();
    if (change === "started") {
      if (this.#playback.unplayed && this.#interrupted === null) this.#interrupted = performance.now();
      this.#playback.duck();
      this.#send("speech.started");
      view.microphone.textContent = "Hearing speech";
    }
    if (this.#socket.readyState === WebSocket.OPEN) this.#socket.send(frame);
    if (change === "ended") {
      this.#send("speech.ended");
      view.microphone.textContent = "Listening";
    }
  }

  /** @param {ArrayBuffer} frame */
  #receiveAudio(frame) {
    const segment = new DataView(frame).getUint32(0);
    if (!this.#playback.add(segment, new Int16Array(frame, 4))) return;
    const turn = this.#turns.get(this.#segmentTurns.get(segment) ?? 0);
    if (turn && !turn.heardAudio) {
      turn.heardAudio = true;
      showElapsed(view.timing.audio, turn.submitted);
    }
  }

  /** @param {ServerMessage} message */
  #receive(message) {
    switch (message.type) {
      case "session.ready":
        this.#send("tools.declare", {tools: TOOLS});
        view.connection.textContent = "Connected";
        setInputEnabled(true);
        void this.#listen();
        break;
      case "transcript":
        showTranscript(message.data.stable, message.data.provisional);
        break;
      case "turn.submitted":
        this.#addTurn(message.data);
        break;
      case "tool.calls":
        this.#runTools(message.data.turn, message.data.calls);
        break;
      case "reply.delta": {
        const turn = this.#turn(message.data.turn);
        followComposer(() => {
          const element = this.#ensureTurnElement(turn);
          turn.reply ??= addSpeech(element, "Assistant");
          turn.reply.textContent += message.data.text;
        });
        if (!turn.heardText) {
          turn.heardText = true;
          showElapsed(view.timing.text, turn.submitted);
        }
        break;
      }
      case "reply.end":
        break;
      case "reply.spoken":
        if (message.data.turn === this.#hangUpTurn) this.stop();
        break;
      case "segment.start":
        this.#segmentTurns.set(message.data.segment, message.data.turn);
        this.#playback.start(message.data.segment);
        break;
      case "segment.end":
        this.#playback.end(message.data.segment);
        break;
      case "playback.resume":
        if (this.#playback.unduck()) this.#finishInterruption();
        break;
      case "playback.cancel":
        this.#playback.cancel(message.data.throughSegment);
        break;
      case "error":
        showError(`${COMPONENTS[message.data.component]}: ${message.data.message}`);
        if (message.data.component === "recognizer") {
          this.#releaseMicrophone();
          view.microphone.textContent = "Microphone off";
        }
        break;
    }
  }

  /** @param {{turn: number, text: string, source: "speech" | "typed" | "tool"}} submitted */
  #addTurn({turn, text, source}) {
    if (source === "tool") {
      this.#turns.set(turn, {submitted: performance.now(), element: null, reply: null, heardText: false, heardAudio: false});
      return;
    }
    const element = document.createElement("li");
    addSpeech(element, "You").textContent = text;
    followComposer(() => view.conversation.append(element));
    this.#turns.set(turn, {submitted: performance.now(), element, reply: null, heardText: false, heardAudio: false});
    if (source !== "speech") return;
    showTranscript("", "");
    if (this.#lastSpeech !== null) showElapsed(view.timing.turn, this.#lastSpeech);
    this.#lastSpeech = null;
  }

  /** @param {number} turnIdentifier @param {Array<{id: string, name: string, arguments: string}>} calls */
  #runTools(turnIdentifier, calls) {
    const turn = this.#turn(turnIdentifier);
    const entry = document.createElement("div");
    entry.className = "tool";
    const label = document.createElement("p");
    label.className = "speaker";
    label.textContent = "Tool";
    entry.append(label);
    const lines = calls.map((call) => {
      const line = document.createElement("p");
      line.className = "tool-line";
      const name = document.createElement("span");
      name.className = "tool-name";
      name.textContent = call.name;
      const result = document.createElement("span");
      result.className = "tool-result";
      line.append(name, ": ", result);
      entry.append(line);
      return result;
    });
    followComposer(() => {
      this.#ensureTurnElement(turn).append(entry);
    });
    const results = calls.map((call, index) => {
      const content = runTool(call);
      followComposer(() => {
        lines[index].textContent = content;
      });
      return {id: call.id, content};
    });
    if (calls.some(isHangUp)) {
      this.#hangUpTurn ??= turnIdentifier;
      return;
    }
    if (results.length > 0) this.#send("tool.results", {results});
  }

  /** @param {Turn} turn */
  #ensureTurnElement(turn) {
    if (turn.element === null) {
      turn.element = document.createElement("li");
      view.conversation.append(turn.element);
    }
    return turn.element;
  }

  /** @param {number} identifier */
  #turn(identifier) {
    const turn = this.#turns.get(identifier);
    if (!turn) throw new Error(`reply for unknown turn ${identifier}`);
    return turn;
  }

  #finishInterruption() {
    if (this.#interrupted === null) return;
    showElapsed(view.timing.interruption, this.#interrupted);
    this.#interrupted = null;
  }
}

/** @type {Session | null} */
let session = null;

view.toggle.addEventListener("click", () => {
  if (session) {
    session.stop();
    return;
  }
  view.errors.replaceChildren();
  view.conversation.replaceChildren();
  for (const timing of Object.values(view.timing)) timing.textContent = "–";
  view.connection.textContent = "Connecting…";
  view.toggle.textContent = "Stop";
  session = new Session(() => {
    session = null;
    view.toggle.textContent = "Start";
  });
});

view.composer.addEventListener("submit", (event) => {
  event.preventDefault();
  const text = view.message.value.trim();
  if (!session || !text) return;
  session.sendText(text);
  view.message.value = "";
});
