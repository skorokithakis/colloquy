// @ts-check

const OUTPUT_RATE = 16000;
const FRAME_SAMPLES = OUTPUT_RATE / 50;

// Resampled here because some browsers refuse to connect a microphone to an
// AudioContext whose rate differs from the device's.
class Capture extends AudioWorkletProcessor {
  #frame = new Int16Array(FRAME_SAMPLES);
  #length = 0;
  #sum = 0;
  #weight = 0;
  #ratio = sampleRate / OUTPUT_RATE;

  /** @param {Float32Array[][]} inputs */
  process(inputs) {
    for (const sample of inputs[0][0] ?? []) {
      // Each output sample averages `ratio` input samples, splitting the ones
      // that straddle a boundary.
      let available = 1;
      while (available > 0) {
        const taken = Math.min(available, this.#ratio - this.#weight);
        this.#sum += sample * taken;
        this.#weight += taken;
        available -= taken;
        if (this.#weight >= this.#ratio - 1e-9) this.#emit();
      }
    }
    return true;
  }

  #emit() {
    const value = Math.max(-1, Math.min(1, this.#sum / this.#weight));
    this.#frame[this.#length++] = Math.round(value * 32767);
    this.#sum = 0;
    this.#weight = 0;
    if (this.#length < FRAME_SAMPLES) return;
    this.port.postMessage(this.#frame.buffer, [this.#frame.buffer]);
    this.#frame = new Int16Array(FRAME_SAMPLES);
    this.#length = 0;
  }
}

registerProcessor("capture", Capture);
