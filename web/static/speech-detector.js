// @ts-check

const MINIMUM_THRESHOLD = 0.015;
const THRESHOLD_ABOVE_NOISE = 3;
const FRAMES_TO_START = 3;
const FRAMES_TO_END = 25;
const QUIET_ADAPTATION = 0.02;
// Still adapting during speech lets a lasting rise in background noise stop
// counting as speech.
const SPEECH_ADAPTATION = 0.002;

/** Detects speech from loudness in consecutive 20 millisecond frames. */
export class SpeechDetector {
  speaking = false;
  /** Whether the latest frame was loud enough to be speech. */
  loud = false;
  #noise = 0;
  #streak = 0;

  /**
   * @param {Int16Array} frame
   * @returns {"started" | "ended" | null} The change this frame caused.
   */
  process(frame) {
    let squares = 0;
    for (const sample of frame) squares += (sample / 32768) ** 2;
    const level = Math.sqrt(squares / frame.length);
    this.loud = level > Math.max(MINIMUM_THRESHOLD, this.#noise * THRESHOLD_ABOVE_NOISE);

    const adaptation = this.speaking ? SPEECH_ADAPTATION : QUIET_ADAPTATION;
    this.#noise = level < this.#noise ? level : this.#noise + (level - this.#noise) * adaptation;

    this.#streak = this.loud === this.speaking ? 0 : this.#streak + 1;
    if (this.#streak < (this.speaking ? FRAMES_TO_END : FRAMES_TO_START)) return null;
    this.#streak = 0;
    this.speaking = this.loud;
    return this.loud ? "started" : "ended";
  }
}
