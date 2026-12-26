// @ts-check

const SAMPLE_RATE = 24000;
const PROGRESS_INTERVAL_MILLISECONDS = 200;

/**
 * @typedef {{buffer: AudioBuffer, source: AudioBufferSourceNode, start: number}} Chunk
 * @typedef {{chunks: Chunk[], ended: boolean, reportedMilliseconds: number}} Segment
 * @typedef {{segment: number, playedMilliseconds: number, finished: boolean}} Progress
 */

/** Plays reply segments in order and reports how much of each was heard. */
export class Playback {
  #context = new AudioContext();
  /** @type {Map<number, Segment>} */
  #segments = new Map();
  #cancelledThrough = 0;
  #queuedUntil = 0;
  #pauses = 0;
  #report;
  #timer;

  /**
   * Must be constructed from a user gesture, or the browser keeps it silent.
   * @param {(progress: Progress) => void} report
   */
  constructor(report) {
    this.#report = report;
    this.#timer = setInterval(() => this.#reportProgress(), PROGRESS_INTERVAL_MILLISECONDS);
  }

  /** @param {number} segment */
  start(segment) {
    if (segment > this.#cancelledThrough) {
      this.#segments.set(segment, {chunks: [], ended: false, reportedMilliseconds: -1});
    }
  }

  /**
   * @param {number} segment
   * @param {Int16Array} samples
   * @returns {boolean} False if the audio is stale and was dropped.
   */
  add(segment, samples) {
    const entry = this.#segments.get(segment);
    if (!entry || samples.length === 0) return false;
    const buffer = this.#context.createBuffer(1, samples.length, SAMPLE_RATE);
    buffer.getChannelData(0).set(Float32Array.from(samples, (sample) => sample / 32768));
    entry.chunks.push(this.#schedule(buffer));
    return true;
  }

  /** @param {number} segment */
  end(segment) {
    const entry = this.#segments.get(segment);
    if (entry) entry.ended = true;
  }

  /** Whether some of the audio received so far has not been played. */
  get unplayed() {
    return this.#queuedUntil > this.#context.currentTime;
  }

  pause() {
    this.#pauses++;
    void this.#context.suspend();
    this.#reportProgress();
  }

  /**
   * Answers one pause. Playback continues once every pause has been answered.
   * @returns {boolean} True if playback continues.
   */
  resume() {
    if (this.#pauses > 0) this.#pauses--;
    if (this.#pauses > 0) return false;
    void this.#context.resume();
    return true;
  }

  /**
   * Discards cancelled segments. A pause stays in effect.
   * @param {number} throughSegment
   */
  cancel(throughSegment) {
    this.#cancelledThrough = Math.max(this.#cancelledThrough, throughSegment);
    const remaining = [];
    for (const [segment, entry] of this.#segments) {
      if (segment > this.#cancelledThrough) {
        remaining.push(entry);
        continue;
      }
      for (const chunk of entry.chunks) chunk.source.stop();
      this.#segments.delete(segment);
    }
    // Later segments were scheduled behind the discarded audio; move them up.
    this.#queuedUntil = this.#context.currentTime;
    for (const entry of remaining) {
      entry.chunks = entry.chunks.map((chunk) => {
        chunk.source.stop();
        return this.#schedule(chunk.buffer);
      });
    }
  }

  close() {
    clearInterval(this.#timer);
    this.#segments.clear();
    void this.#context.close();
  }

  /**
   * @param {AudioBuffer} buffer
   * @returns {Chunk}
   */
  #schedule(buffer) {
    const source = this.#context.createBufferSource();
    source.buffer = buffer;
    source.connect(this.#context.destination);
    const start = Math.max(this.#queuedUntil, this.#context.currentTime);
    source.start(start);
    this.#queuedUntil = start + buffer.duration;
    return {buffer, source, start};
  }

  #reportProgress() {
    const now = this.#context.currentTime;
    for (const [segment, entry] of this.#segments) {
      let played = 0;
      let total = 0;
      for (const {buffer, start} of entry.chunks) {
        played += Math.min(Math.max(now - start, 0), buffer.duration);
        total += buffer.duration;
      }
      const playedMilliseconds = Math.round(played * 1000);
      const finished = entry.ended && playedMilliseconds >= Math.round(total * 1000);
      const started = entry.chunks.length > 0 && now > entry.chunks[0].start;
      if (!finished && (!started || playedMilliseconds === entry.reportedMilliseconds)) continue;
      entry.reportedMilliseconds = playedMilliseconds;
      this.#report({segment, playedMilliseconds, finished});
      if (finished) this.#segments.delete(segment);
    }
  }
}
