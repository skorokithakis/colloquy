package session

import (
	"context"
	"errors"
	"reflect"
	"sync"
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

type stopReply struct {
	result provider.StopResult
	err    error
}

type steeringStopCall struct {
	ctx     context.Context
	request uint32
	finish  chan stopReply
}

type fakeSteering struct {
	responses chan steeringResponseCall
	stops     chan steeringStopCall

	mu         sync.Mutex
	holdCancel map[uint32]bool
}

func (f *fakeSteering) holdCancellationFor(request uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.holdCancel == nil {
		f.holdCancel = map[uint32]bool{}
	}
	f.holdCancel[request] = true
}

func (f *fakeSteering) holdsCancellation(request uint32) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.holdCancel[request]
}

func newFakeSteering() *fakeSteering {
	return &fakeSteering{
		responses: make(chan steeringResponseCall, 10),
		stops:     make(chan steeringStopCall, 10),
	}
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
		if f.holdsCancellation(request) {
			return <-call.finish
		}
		return ctx.Err()
	}
}

func (f *fakeSteering) Stop(ctx context.Context, request uint32) (provider.StopResult, error) {
	call := steeringStopCall{ctx, request, make(chan stopReply)}
	f.stops <- call
	select {
	case reply := <-call.finish:
		return reply.result, reply.err
	case <-ctx.Done():
		return 0, ctx.Err()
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

func (h *steeringHarness) expectNoStop() {
	h.t.Helper()
	select {
	case call := <-h.steering.stops:
		h.t.Fatalf("sent stop control for request %d", call.request)
	case <-time.After(50 * time.Millisecond):
	}
}

func (h *steeringHarness) client(message protocol.ClientMessage) {
	h.connection.in <- message
}

func (h *steeringHarness) speechStarted() {
	h.client(protocol.SpeechStarted{})
	h.client(protocol.PlaybackProgress{})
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

	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	second := receive(t, h.steering.responses)
	if second.request != 2 || second.message != "second" {
		t.Fatalf("second call = %+v", second)
	}
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.expectNone()

	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "First. "})
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "First. "})

	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.expect(protocol.CancelAvailable{Turn: 2})
	h.finish(second, nil)
	h.expectNone()

	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 1, Target: 2})
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Updated. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Updated. "})
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.CancelAvailable{Turn: 0})
	h.disconnect()
}

func TestSteeringMarkerBeforeCorrectionEvents(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)

	// The marker and routed text arrive before the correction stream's own
	// events and acknowledgement.
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 1, Target: 2})
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 2})
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Updated. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Updated. "})
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.expectNone()
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.finish(second, nil)
	h.expectNone()
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.CancelAvailable{Turn: 0})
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

func TestSteeringCancelDropsSteeredCorrectionsAndKeepsMicrophone(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "Working. "})
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Working. "})

	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.expect(protocol.CancelAvailable{Turn: 2})

	h.client(protocol.InputCancel{Turn: 2})
	stop := receive(t, h.steering.stops)
	if stop.request != 1 {
		t.Fatalf("stop request = %d, want target stream 1", stop.request)
	}
	stop.finish <- stopReply{result: provider.StopStopped}
	h.expect(
		protocol.ReplyEnd{Turn: 1},
		protocol.ReplyEnd{Turn: 2},
		protocol.CancelAvailable{Turn: 0},
	)

	// Late output from either stream is dropped rather than revived.
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "late"})
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "late"})
	h.expectNone()

	// The microphone stays active and the next turn still runs.
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.recognizer.transcripts <- provider.Transcript{Provisional: "after"}
	h.expect(protocol.Transcript{Provisional: "after"})
	h.client(protocol.TextInput{Text: "next"})
	h.expect(protocol.TurnSubmitted{Turn: 3, Text: "next", Source: protocol.Typed})
	next := receive(t, h.steering.responses)
	if next.message != "next" {
		t.Fatalf("next message = %q", next.message)
	}
	h.finish(next, nil)
	h.expect(protocol.ReplyEnd{Turn: 3})
	h.disconnect()
}

func TestSteeringCancelKeepsUnconfirmedCorrectionOpen(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.expectNone()

	h.client(protocol.InputCancel{Turn: 1})
	stop := receive(t, h.steering.stops)
	if stop.request != 1 {
		t.Fatalf("stop request = %d", stop.request)
	}
	stop.finish <- stopReply{result: provider.StopStopped}
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 2})

	// The unconfirmed correction is an ordinary stream, so it keeps its reply.
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Ordinary B. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Ordinary B. "})

	// Only the backend's stopped event ends it.
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStopped, Request: 2})
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.CancelAvailable{Turn: 0})
	h.expectNone()
	h.disconnect()
}

func TestSteeringCancelSilencesAudio(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "Working. "})
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Working. "})
	synthesis := receive(t, h.synthesizer)
	if err := synthesis.emit([]byte("a1")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: "Working."}, audio{1, "a1"})

	h.client(protocol.InputCancel{Turn: 1})
	stop := receive(t, h.steering.stops)
	stop.finish <- stopReply{result: provider.StopStopped}
	h.expect(
		protocol.PlaybackCancel{ThroughSegment: 1},
		protocol.ReplyEnd{Turn: 1},
		protocol.CancelAvailable{Turn: 0},
	)
	_ = synthesis.emit([]byte("late"))
	h.expectNone()
	h.disconnect()
}

func TestSteeringCancelTargetsOldestAndKeepsNewInput(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})

	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.expectNone()

	h.client(protocol.InputCancel{Turn: 1})
	stop := receive(t, h.steering.stops)
	if stop.request != 1 {
		t.Fatalf("stop request = %d, want oldest stream 1", stop.request)
	}
	h.expectNoSteeringCall()

	h.client(protocol.TextInput{Text: "after"})
	h.expect(protocol.TurnSubmitted{Turn: 3, Text: "after", Source: protocol.Typed})
	h.expectNoSteeringCall()

	stop.finish <- stopReply{result: provider.StopStopped}
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 2})
	next := receive(t, h.steering.responses)
	if next.request != 3 || next.message != "after" {
		t.Fatalf("next call = %+v", next)
	}
	h.emit(next, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 3, Stoppable: true})
	h.expectNone()
	h.emit(next, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 3, Text: "New. "})
	h.expect(protocol.ReplyDelta{Turn: 3, Text: "New. "})
	synthesis := receive(t, h.synthesizer)
	if synthesis.text != "New." {
		t.Fatalf("new reply was muted or wrong phrase: %q", synthesis.text)
	}
	h.finish(next, nil)
	h.expect(protocol.ReplyEnd{Turn: 3})
	h.finish(second, nil)
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.CancelAvailable{Turn: 0})
	h.disconnect()
}

func TestSteeringCancelDiscardsHeldSpeech(t *testing.T) {
	held := patient
	held.turnGrace = time.Hour
	h := startSteering(t, held)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.recognizer.transcripts <- provider.Transcript{Stable: "held", EndOfTurn: true}
	h.expect(protocol.Transcript{Stable: "held"})

	h.client(protocol.InputCancel{Turn: 1})
	stop := receive(t, h.steering.stops)
	stop.finish <- stopReply{result: provider.StopStopped}
	h.expect(
		protocol.Transcript{},
		protocol.ReplyEnd{Turn: 1},
		protocol.CancelAvailable{Turn: 0},
	)
	h.expectNoSteeringCall()
	h.disconnect()
}

func TestSteeringCancelHeldSpeechKeepsLaterSpeechSeparate(t *testing.T) {
	t.Run("grace fires during cancel pending", func(t *testing.T) {
		held := patient
		held.turnGrace = 100 * time.Millisecond
		h := startSteering(t, held)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.Microphone{PCM: []byte{0, 0}})
		h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old"})

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		h.recognizer.transcripts <- provider.Transcript{Stable: "new", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "new"})
		time.Sleep(200 * time.Millisecond)
		h.expectNone()
		h.expectNoSteeringCall()

		stop.finish <- stopReply{result: provider.StopStopped}
		h.expect(
			protocol.ReplyEnd{Turn: 1},
			protocol.CancelAvailable{Turn: 0},
			protocol.TurnSubmitted{Turn: 2, Text: "new", Source: protocol.Speech},
		)
		next := receive(t, h.steering.responses)
		if next.request != 2 || next.message != "new" {
			t.Fatalf("next call = %+v", next)
		}
		h.disconnect()
	})
	t.Run("grace fires after cancel", func(t *testing.T) {
		held := patient
		held.turnGrace = 300 * time.Millisecond
		h := startSteering(t, held)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.Microphone{PCM: []byte{0, 0}})
		h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old"})

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		h.recognizer.transcripts <- provider.Transcript{Stable: "new", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "new"})
		stop.finish <- stopReply{result: provider.StopStopped}
		h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 0})
		h.expectNoSteeringCall()

		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "new", Source: protocol.Speech})
		next := receive(t, h.steering.responses)
		if next.request != 2 || next.message != "new" {
			t.Fatalf("next call = %+v", next)
		}
		h.disconnect()
	})
	t.Run("old grace does not send cancelled speech", func(t *testing.T) {
		held := patient
		held.turnGrace = 100 * time.Millisecond
		h := startSteering(t, held)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.Microphone{PCM: []byte{0, 0}})
		h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old"})

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		time.Sleep(200 * time.Millisecond)
		h.expectNoSteeringCall()
		stop.finish <- stopReply{result: provider.StopStopped}
		h.expect(protocol.Transcript{}, protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 0})
		h.expectNoSteeringCall()
		h.disconnect()
	})
}

func TestSteeringCancelRestoresHeldSpeechOnFailure(t *testing.T) {
	held := patient
	held.turnGrace = 100 * time.Millisecond
	h := startSteering(t, held)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
	h.expect(protocol.Transcript{Stable: "old"})

	h.client(protocol.InputCancel{Turn: 1})
	stop := receive(t, h.steering.stops)
	stop.finish <- stopReply{err: errors.New("control failed")}
	h.expect(
		protocol.Failure{Component: protocol.Responder, Message: "Cancellation failed. The reply may still continue."},
		protocol.Transcript{Stable: "old"},
		protocol.TurnSubmitted{Turn: 2, Text: "old", Source: protocol.Speech},
	)
	next := receive(t, h.steering.responses)
	if next.request != 2 || next.message != "old" {
		t.Fatalf("next call = %+v", next)
	}
	h.disconnect()
}

func TestSteeringCancelStaleInputShowsError(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.client(protocol.InputCancel{Turn: 2})
	h.expect(
		protocol.Failure{Component: protocol.Responder, Message: "Cancellation is no longer available."},
	)
	h.expectNoStop()
	h.expectNone()
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 0})
	h.disconnect()
}

func TestSteeringCancelOutcomesShowErrorsAndResumeDispatch(t *testing.T) {
	cases := map[string]struct {
		reply   stopReply
		message string
	}{
		"failed": {
			reply:   stopReply{err: errors.New("control failed")},
			message: "Cancellation failed. The reply may still continue.",
		},
		"ignored": {
			reply:   stopReply{result: provider.StopIgnored},
			message: "Cancellation was not applied. The reply may still continue.",
		},
		"stale": {
			reply:   stopReply{err: provider.ErrStopStale},
			message: "Cancellation is no longer available.",
		},
		"unsupported": {
			reply:   stopReply{err: provider.ErrStopUnsupported},
			message: "Cancellation is not available for this reply.",
		},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			h := startSteering(t, patient)
			h.client(protocol.TextInput{Text: "first"})
			h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
			first := receive(t, h.steering.responses)
			h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
			h.expect(protocol.CancelAvailable{Turn: 1})

			h.client(protocol.InputCancel{Turn: 1})
			stop := receive(t, h.steering.stops)
			h.client(protocol.TextInput{Text: "after"})
			h.expect(protocol.TurnSubmitted{Turn: 2, Text: "after", Source: protocol.Typed})
			h.expectNoSteeringCall()

			stop.finish <- test.reply
			h.expect(protocol.Failure{Component: protocol.Responder, Message: test.message})
			next := receive(t, h.steering.responses)
			if next.request != 2 || next.message != "after" {
				t.Fatalf("next call = %+v", next)
			}
			h.disconnect()
		})
	}
}

func TestSteeringCancelLeavesUnrelatedStream(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.expectNone()
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Old B. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Old B. "})

	h.client(protocol.InputCancel{Turn: 1})
	stop := receive(t, h.steering.stops)
	if stop.request != 1 {
		t.Fatalf("stop request = %d", stop.request)
	}
	stop.finish <- stopReply{result: provider.StopStopped}
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 2})

	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Late B. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Late B. "})
	h.expectNone()
	h.finish(second, nil)
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.CancelAvailable{Turn: 0})
	h.disconnect()
}

func TestSteeringDeadCorrectionWaitsForEarlierStream(t *testing.T) {
	t.Run("later marker delivers answer", func(t *testing.T) {
		h := startSteering(t, patient)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.TextInput{Text: "second"})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
		second := receive(t, h.steering.responses)
		h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
		h.expectNone()

		h.finish(second, errors.New("correction stream lost"))
		h.expectNone()

		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 1, Target: 2})
		h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 2})
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Answer on A. "})
		h.expect(protocol.ReplyDelta{Turn: 2, Text: "Answer on A. "})
		h.finish(first, nil)
		h.expect(protocol.ReplyEnd{Turn: 2}, protocol.CancelAvailable{Turn: 0})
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
			protocol.Failure{Component: protocol.Responder, Message: "The reply failed. Your message may or may not have been acted on, and it was not sent again."},
			protocol.ReplyEnd{Turn: 2},
		)
		h.disconnect()
	})
}

func TestSteeringCancelKeepsUnrelatedAudio(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.expectNone()
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Second. "})
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Second. "})
	synthesis := receive(t, h.synthesizer)
	if err := synthesis.emit([]byte("b1")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 2, Segment: 1, Text: "Second."}, audio{1, "b1"})

	h.client(protocol.InputCancel{Turn: 1})
	stop := receive(t, h.steering.stops)
	if stop.request != 1 {
		t.Fatalf("stop request = %d", stop.request)
	}
	stop.finish <- stopReply{result: provider.StopStopped}
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 2})
	h.expectNone()
	h.finish(second, nil)
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.CancelAvailable{Turn: 0})
	h.disconnect()
}

func TestSteeringLateSteeredAckAfterCancelEndsReplyOnce(t *testing.T) {
	h := startSteering(t, patient)
	h.steering.holdCancellationFor(1)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
	h.expect(protocol.CancelAvailable{Turn: 1})
	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.expectNone()

	h.client(protocol.InputCancel{Turn: 1})
	stop := receive(t, h.steering.stops)
	stop.finish <- stopReply{result: provider.StopStopped}
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.CancelAvailable{Turn: 2})

	// The cancelled target is still in the map until its stream returns.
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.CancelAvailable{Turn: 0})
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.expectNone()
	h.finish(second, nil)
	h.expectNone()
	h.finish(first, context.Canceled)
	h.expectNone()
	h.disconnect()
}

func TestSteeringCancelRejectionRestoresHeldGrace(t *testing.T) {
	t.Run("before expiry", func(t *testing.T) {
		held := patient
		held.turnGrace = 300 * time.Millisecond
		h := startSteering(t, held)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.Microphone{PCM: []byte{0, 0}})
		h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old"})

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		stop.finish <- stopReply{err: errors.New("control failed")}
		h.expect(
			protocol.Failure{Component: protocol.Responder, Message: "Cancellation failed. The reply may still continue."},
			protocol.Transcript{Stable: "old"},
		)
		time.Sleep(100 * time.Millisecond)
		h.expectNone()
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "old", Source: protocol.Speech})
		if call := receive(t, h.steering.responses); call.request != 2 || call.message != "old" {
			t.Fatalf("call = %+v", call)
		}
		h.disconnect()
	})
	t.Run("continuation preserved", func(t *testing.T) {
		held := patient
		held.turnGrace = 150 * time.Millisecond
		h := startSteering(t, held)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.Microphone{PCM: []byte{0, 0}})
		h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old"})
		h.speechStarted()

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		stop.finish <- stopReply{err: errors.New("control failed")}
		h.expect(
			protocol.Failure{Component: protocol.Responder, Message: "Cancellation failed. The reply may still continue."},
			protocol.Transcript{Stable: "old"},
		)
		time.Sleep(250 * time.Millisecond)
		h.expectNone()
		h.expectNoSteeringCall()

		h.recognizer.transcripts <- provider.Transcript{Provisional: "more"}
		h.expect(protocol.Transcript{Stable: "old", Provisional: "more"})
		h.recognizer.transcripts <- provider.Transcript{Stable: "more", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old more"})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "old more", Source: protocol.Speech})
		if call := receive(t, h.steering.responses); call.request != 2 || call.message != "old more" {
			t.Fatalf("call = %+v", call)
		}
		h.disconnect()
	})
	t.Run("provisional before rejection", func(t *testing.T) {
		held := patient
		held.turnGrace = 150 * time.Millisecond
		h := startSteering(t, held)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.Microphone{PCM: []byte{0, 0}})
		h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old"})
		h.speechStarted()

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		h.recognizer.transcripts <- provider.Transcript{Provisional: "more"}
		h.expect(protocol.Transcript{Provisional: "more"})
		stop.finish <- stopReply{err: errors.New("control failed")}
		h.expect(
			protocol.Failure{Component: protocol.Responder, Message: "Cancellation failed. The reply may still continue."},
			protocol.Transcript{Stable: "old", Provisional: "more"},
		)
		h.expectNone()
		h.recognizer.transcripts <- provider.Transcript{Stable: "more", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old more"})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "old more", Source: protocol.Speech})
		if call := receive(t, h.steering.responses); call.request != 2 || call.message != "old more" {
			t.Fatalf("call = %+v", call)
		}
		h.disconnect()
	})
	t.Run("finalized before rejection", func(t *testing.T) {
		held := patient
		held.turnGrace = 300 * time.Millisecond
		h := startSteering(t, held)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.Microphone{PCM: []byte{0, 0}})
		h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "old"})
		h.speechStarted()

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		h.recognizer.transcripts <- provider.Transcript{Stable: "more", EndOfTurn: true}
		h.expect(protocol.Transcript{Stable: "more"})
		stop.finish <- stopReply{err: errors.New("control failed")}
		h.expect(
			protocol.Failure{Component: protocol.Responder, Message: "Cancellation failed. The reply may still continue."},
			protocol.Transcript{Stable: "old more"},
		)
		h.expectNone()
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "old more", Source: protocol.Speech})
		if call := receive(t, h.steering.responses); call.request != 2 || call.message != "old more" {
			t.Fatalf("call = %+v", call)
		}
		h.disconnect()
	})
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
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.finish(second, nil)
	h.expect(protocol.ReplyEnd{Turn: 3})
	h.finish(third, nil)
	h.expectNone()
	h.finish(first, nil)
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.disconnect()
}

func TestSteeringFailedCancelRestoresHeldSpeechFirst(t *testing.T) {
	outcomes := map[string]stopReply{
		"failed":  {err: errors.New("control failed")},
		"ignored": {result: provider.StopIgnored},
	}
	for name, outcome := range outcomes {
		t.Run(name+"/typed", func(t *testing.T) {
			held := patient
			held.turnGrace = time.Hour
			h := startSteering(t, held)
			h.client(protocol.TextInput{Text: "first"})
			h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
			first := receive(t, h.steering.responses)
			h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
			h.expect(protocol.CancelAvailable{Turn: 1})
			h.client(protocol.Microphone{PCM: []byte{0, 0}})
			h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
			h.expect(protocol.Transcript{Stable: "old"})

			h.client(protocol.InputCancel{Turn: 1})
			stop := receive(t, h.steering.stops)
			h.client(protocol.TextInput{Text: "after"})
			h.expectNone()
			stop.finish <- outcome
			wantFailure := "Cancellation failed. The reply may still continue."
			if outcome.result == provider.StopIgnored {
				wantFailure = "Cancellation was not applied. The reply may still continue."
			}
			h.expect(
				protocol.Failure{Component: protocol.Responder, Message: wantFailure},
				protocol.Transcript{Stable: "old"},
				protocol.TurnSubmitted{Turn: 2, Text: "old", Source: protocol.Speech},
				protocol.TurnSubmitted{Turn: 3, Text: "after", Source: protocol.Typed},
			)
			oldCall := receive(t, h.steering.responses)
			if oldCall.request != 2 || oldCall.message != "old" {
				t.Fatalf("first call = %+v", oldCall)
			}
			h.emit(oldCall, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
			typedCall := receive(t, h.steering.responses)
			if typedCall.request != 3 || typedCall.message != "after" {
				t.Fatalf("second call = %+v", typedCall)
			}
			h.disconnect()
		})
		t.Run(name+"/finalized", func(t *testing.T) {
			held := patient
			held.turnGrace = 100 * time.Millisecond
			h := startSteering(t, held)
			h.client(protocol.TextInput{Text: "first"})
			h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
			first := receive(t, h.steering.responses)
			h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
			h.expect(protocol.CancelAvailable{Turn: 1})
			h.client(protocol.Microphone{PCM: []byte{0, 0}})
			h.recognizer.transcripts <- provider.Transcript{Stable: "old", EndOfTurn: true}
			h.expect(protocol.Transcript{Stable: "old"})

			h.client(protocol.InputCancel{Turn: 1})
			stop := receive(t, h.steering.stops)
			h.recognizer.transcripts <- provider.Transcript{Stable: "spoken", EndOfTurn: true}
			h.expect(protocol.Transcript{Stable: "spoken"})
			time.Sleep(200 * time.Millisecond)
			h.expectNone()
			stop.finish <- outcome
			wantFailure := "Cancellation failed. The reply may still continue."
			if outcome.result == provider.StopIgnored {
				wantFailure = "Cancellation was not applied. The reply may still continue."
			}
			h.expect(
				protocol.Failure{Component: protocol.Responder, Message: wantFailure},
				protocol.Transcript{Stable: "old"},
				protocol.TurnSubmitted{Turn: 2, Text: "old", Source: protocol.Speech},
				protocol.TurnSubmitted{Turn: 3, Text: "spoken", Source: protocol.Speech},
			)
			oldCall := receive(t, h.steering.responses)
			if oldCall.request != 2 || oldCall.message != "old" {
				t.Fatalf("first call = %+v", oldCall)
			}
			h.emit(oldCall, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2})
			spokenCall := receive(t, h.steering.responses)
			if spokenCall.request != 3 || spokenCall.message != "spoken" {
				t.Fatalf("second call = %+v", spokenCall)
			}
			h.disconnect()
		})
	}
}

func TestSteeringStoppedEventBeforeControlResponse(t *testing.T) {
	t.Run("original stream", func(t *testing.T) {
		h := startSteering(t, patient)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "Working. "})
		h.expect(protocol.ReplyDelta{Turn: 1, Text: "Working. "})
		synthesis := receive(t, h.synthesizer)
		if err := synthesis.emit([]byte("a1")); err != nil {
			t.Fatal(err)
		}
		h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: "Working."}, audio{1, "a1"})

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		h.client(protocol.TextInput{Text: "after"})
		h.expect(
			protocol.PlaybackCancel{ThroughSegment: 1},
			protocol.TurnSubmitted{Turn: 2, Text: "after", Source: protocol.Typed},
		)
		h.expectNoSteeringCall()

		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStopped, Request: 1})
		h.expect(
			protocol.ReplyEnd{Turn: 1},
			protocol.CancelAvailable{Turn: 0},
		)
		next := receive(t, h.steering.responses)
		if next.request != 2 || next.message != "after" {
			t.Fatalf("next call = %+v", next)
		}
		stop.finish <- stopReply{result: provider.StopStopped}
		h.expectNone()
		h.disconnect()
	})
	t.Run("pending stream", func(t *testing.T) {
		h := startSteering(t, patient)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.steering.responses)
		h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1, Stoppable: true})
		h.expect(protocol.CancelAvailable{Turn: 1})
		h.client(protocol.TextInput{Text: "second"})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
		second := receive(t, h.steering.responses)
		h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
		h.expectNone()

		h.client(protocol.InputCancel{Turn: 1})
		stop := receive(t, h.steering.stops)
		h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStopped, Request: 2})
		h.expect(
			protocol.ReplyEnd{Turn: 1},
			protocol.ReplyEnd{Turn: 2},
			protocol.CancelAvailable{Turn: 0},
		)
		stop.finish <- stopReply{result: provider.StopStopped}
		h.expectNone()
		h.disconnect()
	})
}

func TestSteeringCancelUnavailableAndFailureEndsReplies(t *testing.T) {
	h := startSteering(t, patient)
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1})
	h.client(protocol.InputCancel{Turn: 1})
	h.expect(
		protocol.Failure{Component: protocol.Responder, Message: "Cancellation is no longer available."},
	)
	h.expectNoStop()
	h.expectNone()

	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2, Stoppable: true})
	h.expectNone()
	h.emit(second, provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1})
	h.expectNone()
	h.finish(second, nil)
	h.emit(first, provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 1, Target: 2})
	h.expect(protocol.ReplyEnd{Turn: 1})

	h.finish(first, errors.New("stream lost"))
	h.expect(
		protocol.Failure{Component: protocol.Responder, Message: "The reply failed. Your message may or may not have been acted on, and it was not sent again."},
		protocol.ReplyEnd{Turn: 2},
	)
	h.disconnect()
}
