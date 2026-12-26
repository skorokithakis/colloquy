// @ts-check

/**
 * Streams the microphone as 20 millisecond frames of 16 kHz PCM.
 *
 * Aborting the signal releases the device, including while permission is still
 * being requested.
 *
 * @param {AbortSignal} signal
 * @param {(frame: ArrayBuffer) => void} onFrame
 * @param {() => void} onLost Called if the device goes away.
 */
export async function openMicrophone(signal, onFrame, onLost) {
  const stream = await navigator.mediaDevices.getUserMedia({audio: true});
  /** @type {AudioContext | null} */
  let context = null;
  const release = () => {
    for (const track of stream.getTracks()) track.stop();
    if (context && context.state !== "closed") void context.close();
  };
  if (signal.aborted) return release();
  signal.addEventListener("abort", release);
  for (const track of stream.getTracks()) {
    track.addEventListener("ended", () => {
      release();
      onLost();
    });
  }

  try {
    context = new AudioContext();
    await context.audioWorklet.addModule("capture-worklet.js");
    if (signal.aborted) return;
    const capture = new AudioWorkletNode(context, "capture", {numberOfOutputs: 0});
    capture.port.onmessage = ({data}) => {
      if (!signal.aborted) onFrame(data);
    };
    context.createMediaStreamSource(stream).connect(capture);
    await context.resume();
  } catch (error) {
    release();
    throw error;
  }
}
