package session

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"colloquy/internal/protocol"
	"colloquy/internal/provider"
)

type steeringResponseCall struct {
	ctx     context.Context
	request uint32
	message string
	emit    func(provider.SteeringEvent) error
	finish  chan error
}

type fakeSteering struct {
	responses chan steeringResponseCall
}

func newFakeSteering() *fakeSteering {
	return &fakeSteering{responses: make(chan steeringResponseCall, 10)}
}

type fakeSteeringResponder struct {
	steering *fakeSteering
}

func (f *fakeSteeringResponder) Respond(context.Context, string, func(string) error) error {
	return errors.New("serial Respond was used")
}

func (f *fakeSteeringResponder) OpenSteering() provider.Steering { return f.steering }

func (f *fakeSteering) Respond(ctx context.Context, request uint32, message string, emit func(provider.SteeringEvent) error) error {
	call := steeringResponseCall{ctx, request, message, emit, make(chan error)}
	f.responses <- call
	select {
	case err := <-call.finish:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type steeringHarness struct {
	t           *testing.T
	connection  *fakeConnection
	recognizer  *fakeRecognizer
	synthesizer fakeSynthesizer
	steering    *fakeSteering
	done        chan error
}

func startSteering(t *testing.T, timing timing) *steeringHarness {
	t.Helper()
	h := &steeringHarness{
		t:           t,
		connection:  &fakeConnection{make(chan protocol.ClientMessage), make(chan any, 100)},
		recognizer:  &fakeRecognizer{make(chan provider.Transcript), make(chan error, 1), make(chan struct{})},
		synthesizer: make(fakeSynthesizer, 10),
		steering:    newFakeSteering(),
		done:        make(chan error, 1),
	}
	run := newSessionFunc(h.recognizer, h.synthesizer, &fakeSteeringResponder{h.steering}, timing)
	go func() { h.done <- run(context.Background(), h.connection) }()
	h.expect(protocol.Ready{})
	return h
}

func (h *steeringHarness) expect(wanted ...any) {
	h.t.Helper()
	for _, want := range wanted {
		if got := receive(h.t, h.connection.out); !reflect.DeepEqual(got, want) {
			h.t.Fatalf("got %T %+v, want %T %+v", got, got, want, want)
		}
	}
}

func (h *steeringHarness) expectNone() {
	h.t.Helper()
	select {
	case got := <-h.connection.out:
		h.t.Fatalf("unexpected frame %T %+v", got, got)
	case <-time.After(50 * time.Millisecond):
	}
}

func (h *steeringHarness) expectNoSteeringCall() {
	h.t.Helper()
	select {
	case call := <-h.steering.responses:
		h.t.Fatalf("responder called concurrently with %q", call.message)
	case <-time.After(50 * time.Millisecond):
	}
}

func (h *steeringHarness) client(message protocol.ClientMessage) {
	h.connection.in <- message
}

func (h *steeringHarness) emit(call steeringResponseCall, event provider.SteeringEvent) {
	h.t.Helper()
	if err := call.emit(event); err != nil {
		h.t.Fatal(err)
	}
}

func (h *steeringHarness) finish(call steeringResponseCall, err error) {
	h.t.Helper()
	call.finish <- err
}

func (h *steeringHarness) disconnect() {
	h.t.Helper()
	close(h.connection.in)
	if err := receive(h.t, h.done); !errors.Is(err, errDisconnected) {
		h.t.Fatalf("session returned %v", err)
	}
}

func TestSteeringRoutesCorrectionToLatestTurn(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)

	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	h.expectNoSteeringCall()

	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
	second := receive(t, h.steering.responses)
	if second.request != 2 || second.message != "second" {
		t.Fatalf("second call = %+v", second)
	}
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
	h.expectNone()

	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "First. "})
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "First. "})

	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.finish(second, nil)
	h.expectNone()

	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 1, Target: 2})
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Updated. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Updated. "})
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.disconnect()
}

func TestSteeringMarkerBeforeCorrectionEvents(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)

	// The marker and routed text arrive before the correction stream's own
	// events and acknowledgement.
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 1, Target: 2})
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Updated. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Updated. "})
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
	h.expectNone()
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.finish(second, nil)
	h.expectNone()
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.disconnect()
}

func TestSteeringLateCorrectionPreservesBothReplies(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Reply B. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Reply B. "})
	h.finish(second, nil)
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "Late A. "})
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Late A. "})
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.disconnect()
}

func TestSteeringDeadCorrectionWaitsForEarlierStream(t *testing.T) {
	t.Run("later marker delivers answer", func(t *testing.T) {
		h := startSteering(t, patient)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
		h.client(protocol.TextInput{Text: "second"})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
		second := receive(t, h.steering.responses)
		h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
		h.expectNone()

		h.finish(second, errors.New("correction stream lost"))
		h.expectNone()

		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 1, Target: 2})
		h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Answer on A. "})
		h.expect(protocol.ReplyDelta{Turn: 2, Text: "Answer on A. "})
		h.finish(first, nil)
		h.expect(protocol.ReplyEnd{Turn: 2})
		h.disconnect()
	})
	t.Run("earlier ends without marker", func(t *testing.T) {
		h := startSteering(t, patient)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
		h.client(protocol.TextInput{Text: "second"})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
		second := receive(t, h.steering.responses)
		h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
		h.finish(second, errors.New("correction stream lost"))
		h.expectNone()

		h.finish(first, nil)
		h.expect(
			protocol.ReplyEnd{Turn: 1},
			protocol.ReplySpoken{Turn: 1},
			protocol.Failure{Component: protocol.Responder, Message: "The reply failed. Your message may or may not have been acted on, and it was not sent again."},
			protocol.ReplyEnd{Turn: 2},
			protocol.ReplySpoken{Turn: 2},
		)
		h.disconnect()
	})
}

func TestSteeringInterruptionStopsAudioOnly(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "Working. "})
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Working. "})
	synthesis := receive(t, h.synthesizer)
	if err := synthesis.emit([]byte("a1")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: "Working."}, audio{1, "a1"})

	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.client(protocol.SpeechStarted{})
	h.recognizer.transcripts <- provider.Transcript{Provisional: "wait"}
	h.expect(protocol.Transcript{Provisional: "wait"}, protocol.PlaybackCancel{ThroughSegment: 1})

	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "Still. "})
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Still. "})
	if len(h.synthesizer) != 0 {
		t.Fatal("interrupted reply queued speech")
	}
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.disconnect()
}

func TestSteeringTurnGraceHoldsSpeech(t *testing.T) {
	const grace = 300 * time.Millisecond
	h := startSteering(t, timing{quietGrace: time.Second, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	started := time.Now()
	h.recognizer.transcripts <- provider.Transcript{Stable: "held", EndOfTurn: true}
	h.expect(protocol.Transcript{Stable: "held"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "held", Source: protocol.Speech})
	if elapsed := time.Since(started); elapsed < grace {
		t.Fatalf("submitted after %v, before grace %v", elapsed, grace)
	}
	first := receive(t, h.steering.responses)
	if first.request != 1 || first.message != "held" {
		t.Fatalf("first call = %+v", first)
	}
	h.disconnect()
}

func TestSteeringLateSteeredAckEndsReplyOnce(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
	h.expectNone()

	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})

	// The target stream is gone, so the correction's acknowledgement ends its
	// reply immediately, and only once.
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.ReplySpoken{Turn: 2})
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.expectNone()
	h.finish(second, nil)
	h.expectNone()
	h.disconnect()
}

func TestSteeringIndependentCorrectionAppliesBeforeText(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
	h.client(protocol.TextInput{Text: "third"})
	h.expect(protocol.TurnSubmitted{Turn: 3, Text: "third", Source: protocol.Typed})
	third := receive(t, h.steering.responses)
	h.emit(third, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 3})

	// B applies C before emitting any text of its own, then finishes while A is
	// still active. C's reply must still end with B.
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 2, Target: 3})
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.ReplySpoken{Turn: 2})
	h.finish(second, nil)
	h.expect(protocol.ReplyEnd{Turn: 3}, protocol.ReplySpoken{Turn: 3})
	h.finish(third, nil)
	h.expectNone()
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	h.disconnect()
}
