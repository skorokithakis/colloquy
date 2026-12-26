package session

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"colloquy/internal/protocol"
	"colloquy/internal/provider"
)

type audio struct {
	segment uint32
	pcm     string
}

type fakeConnection struct {
	in  chan protocol.ClientMessage
	out chan any
}

var errDisconnected = errors.New("disconnected")

func (f *fakeConnection) Receive(ctx context.Context) (protocol.ClientMessage, error) {
	select {
	case message, open := <-f.in:
		if !open {
			return nil, errDisconnected
		}
		return message, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *fakeConnection) Send(_ context.Context, message protocol.ServerMessage) error {
	f.out <- message
	return nil
}

func (f *fakeConnection) SendAudio(_ context.Context, segment uint32, pcm []byte) error {
	f.out <- audio{segment, string(pcm)}
	return nil
}

type fakeRecognizer struct {
	transcripts chan provider.Transcript
	closed      chan struct{}
}

func (f *fakeRecognizer) Open(context.Context) (provider.RecognitionStream, error) { return f, nil }
func (f *fakeRecognizer) SendAudio(context.Context, []byte) error                  { return nil }
func (f *fakeRecognizer) Close() error                                             { close(f.closed); return nil }
func (f *fakeRecognizer) Receive(ctx context.Context) (provider.Transcript, error) {
	select {
	case transcript := <-f.transcripts:
		return transcript, nil
	case <-ctx.Done():
		return provider.Transcript{}, ctx.Err()
	}
}

type synthesisCall struct {
	ctx    context.Context
	text   string
	emit   func([]byte) error
	finish chan error
}

type fakeSynthesizer chan synthesisCall

// Synthesize ignores cancellation until told to finish, like a provider whose
// audio is already on the way.
func (f fakeSynthesizer) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	call := synthesisCall{ctx, text, emit, make(chan error)}
	f <- call
	select {
	case err := <-call.finish:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-call.finish:
		return err
	case <-time.After(50 * time.Millisecond):
		return ctx.Err()
	}
}

type responseCall struct {
	ctx      context.Context
	message  string
	accepted func()
	emit     func(string) error
	finish   chan error
}

type fakeResponder chan responseCall

func (f fakeResponder) Respond(ctx context.Context, message string, accepted func(), emit func(string) error) error {
	call := responseCall{ctx, message, accepted, emit, make(chan error)}
	f <- call
	// Tests of dispatch order accept "held" messages themselves.
	if !strings.HasPrefix(message, "held") {
		accepted()
	}
	select {
	case err := <-call.finish:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type harness struct {
	t           *testing.T
	connection  *fakeConnection
	recognizer  *fakeRecognizer
	synthesizer fakeSynthesizer
	responder   fakeResponder
	done        chan error
}

func start(t *testing.T, timing timing) *harness {
	t.Helper()
	h := &harness{
		t:           t,
		connection:  &fakeConnection{make(chan protocol.ClientMessage), make(chan any, 100)},
		recognizer:  &fakeRecognizer{make(chan provider.Transcript), make(chan struct{})},
		synthesizer: make(fakeSynthesizer, 10),
		responder:   make(fakeResponder, 10),
		done:        make(chan error, 1),
	}
	run := newSessionFunc(h.recognizer, h.synthesizer, h.responder, timing)
	go func() { h.done <- run(context.Background(), h.connection) }()
	h.expect(protocol.Ready{})
	return h
}

var patient = timing{quietGrace: time.Hour, speechLimit: time.Hour, replyPause: time.Hour}

func receive[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

func (h *harness) expect(wanted ...any) {
	h.t.Helper()
	for _, want := range wanted {
		if got := receive(h.t, h.connection.out); !reflect.DeepEqual(got, want) {
			h.t.Fatalf("got %T %+v, want %T %+v", got, got, want, want)
		}
	}
}

func (h *harness) client(message protocol.ClientMessage) { h.connection.in <- message }

// speechStarted returns once the controller has the message, so that a
// transcript sent next cannot overtake it. The second message does nothing.
func (h *harness) speechStarted() {
	h.client(protocol.SpeechStarted{})
	h.client(protocol.PlaybackProgress{})
}

func (h *harness) hear(text string, endOfTurn bool) {
	transcript := provider.Transcript{Provisional: text}
	if endOfTurn {
		transcript = provider.Transcript{Stable: text, EndOfTurn: true}
	}
	h.recognizer.transcripts <- transcript
}

// settle waits until everything sent before it has been handled, by submitting a
// turn and checking that nothing else was sent first.
func (h *harness) settle(turn uint32, before ...any) responseCall {
	h.t.Helper()
	h.client(protocol.TextInput{Text: "settle"})
	h.expect(before...)
	h.expect(protocol.TurnSubmitted{Turn: turn, Text: "settle", Source: protocol.Typed})
	return receive(h.t, h.responder)
}

// speaking submits a typed turn and returns with its first phrase playing.
func (h *harness) speaking(reply string) (responseCall, synthesisCall) {
	h.t.Helper()
	h.client(protocol.TextInput{Text: "question"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
	response := receive(h.t, h.responder)
	if err := response.emit(reply); err != nil {
		h.t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: reply})
	synthesis := receive(h.t, h.synthesizer)
	if err := synthesis.emit([]byte("a1")); err != nil {
		h.t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: strings.TrimSpace(synthesis.text)}, audio{1, "a1"})
	return response, synthesis
}

func (h *harness) disconnect() {
	h.t.Helper()
	close(h.connection.in)
	if err := receive(h.t, h.done); !errors.Is(err, errDisconnected) {
		h.t.Fatalf("session returned %v", err)
	}
}

func TestDuplicateTurnBoundaries(t *testing.T) {
	h := start(t, patient)
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("yes", false)
	h.hear("yes", true)
	h.hear("yes", true)
	h.hear("", true)
	h.expect(
		protocol.Transcript{Provisional: "yes"},
		protocol.Transcript{Stable: "yes"},
		protocol.TurnSubmitted{Turn: 1, Text: "yes", Source: protocol.Speech},
	)
	receive(t, h.responder)
	h.expect(protocol.Transcript{})

	// Saying the same thing again is a new turn.
	h.hear("yes", false)
	h.hear("yes", true)
	h.expect(
		protocol.Transcript{Provisional: "yes"},
		protocol.Transcript{Stable: "yes"},
		protocol.TurnSubmitted{Turn: 2, Text: "yes", Source: protocol.Speech},
	)
	h.disconnect()
}

func TestCorrectionWhileBusyDropsObsoleteSpeech(t *testing.T) {
	h := start(t, patient)
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	first, synthesis := h.speaking("Booking Monday. Then more. ")

	h.speechStarted()
	h.hear("no, Tuesday", false)
	h.expect(protocol.Transcript{Provisional: "no, Tuesday"}, protocol.PlaybackCancel{ThroughSegment: 1})
	// Delayed audio and completion of the cancelled segment.
	_ = synthesis.emit([]byte("late"))
	synthesis.finish <- nil
	if first.ctx.Err() != nil {
		t.Fatal("agent work was cancelled")
	}
	if err := first.emit("Monday is booked. "); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Monday is booked. "})

	h.hear("no, Tuesday", true)
	h.expect(
		protocol.Transcript{Stable: "no, Tuesday"},
		protocol.TurnSubmitted{Turn: 2, Text: "no, Tuesday", Source: protocol.Speech},
	)
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{})
	second := receive(t, h.responder)
	if err := second.emit("Changing it. "); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Changing it. "})
	next := receive(t, h.synthesizer)
	if next.text != "Changing it." {
		t.Fatalf("synthesized obsolete speech: %q", next.text)
	}
	h.disconnect()
	if second.ctx.Err() == nil {
		t.Fatal("responder still listening after disconnect")
	}
	receive(t, h.recognizer.closed)
	if len(h.responder) != 0 {
		t.Fatal("duplicate prompt")
	}
}

func TestFalseInterruption(t *testing.T) {
	quick := patient
	quick.quietGrace = 10 * time.Millisecond
	h := start(t, quick)
	response, synthesis := h.speaking("One. ")

	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{})
	// The same audio carries on.
	if err := synthesis.emit([]byte("a2")); err != nil {
		t.Fatal(err)
	}
	synthesis.finish <- nil
	h.expect(audio{1, "a2"}, protocol.SegmentEnd{Segment: 1})

	// An empty boundary is also a false alarm.
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	h.hear("", true)
	h.expect(protocol.Transcript{}, protocol.PlaybackResume{})
	response.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.disconnect()
}

func TestConfirmedSpeechStaysPausedUntilItEnds(t *testing.T) {
	quick := patient
	quick.speechLimit = 200 * time.Millisecond
	h := start(t, quick)
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.speaking("One. ")
	h.speechStarted()
	h.hear("wait", false)
	h.expect(protocol.Transcript{Provisional: "wait"}, protocol.PlaybackCancel{ThroughSegment: 1})
	time.Sleep(2 * quick.speechLimit)
	// A typed turn is answered while the user is still talking.
	response := h.settle(2)
	if err := response.emit("Typed reply. "); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Typed reply. "})
	receive(t, h.synthesizer)
	if len(h.connection.out) != 0 {
		t.Fatalf("pause ended early: %+v", <-h.connection.out)
	}
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{})

	// Words that arrive after local speech ends release the pause at once.
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	h.hear("late", false)
	h.expect(protocol.Transcript{Provisional: "late"}, protocol.PlaybackResume{})
	h.disconnect()
}

func TestEarlierBoundaryKeepsNewerSpeechPaused(t *testing.T) {
	quick := patient
	quick.quietGrace = 10 * time.Millisecond
	h := start(t, quick)
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.speechStarted()
	h.hear("first", false)
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.Transcript{Provisional: "first"}, protocol.PlaybackResume{})

	// The user starts again before the recognizer ends the first turn.
	h.speechStarted()
	h.hear("first", true)
	h.expect(protocol.Transcript{Stable: "first"}, protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Speech})
	receive(t, h.responder)
	h.settle(2)
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{})
	h.disconnect()
}

func TestDispatchIsOrdered(t *testing.T) {
	h := start(t, patient)
	for turn, text := range []string{"held 1", "held 2", "held 3"} {
		h.client(protocol.TextInput{Text: text})
		h.expect(protocol.TurnSubmitted{Turn: uint32(turn + 1), Text: text, Source: protocol.Typed})
	}
	first := receive(t, h.responder)
	time.Sleep(20 * time.Millisecond)
	if first.message != "held 1" || len(h.responder) != 0 {
		t.Fatal("submitted before the previous message was received")
	}
	first.accepted()
	second := receive(t, h.responder)
	if second.message != "held 2" {
		t.Fatalf("second = %q", second.message)
	}
	// A failure without a response must not hold up later messages.
	second.finish <- errors.New("unreachable")
	if third := receive(t, h.responder); third.message != "held 3" {
		t.Fatalf("third = %q", third.message)
	}
	h.disconnect()
}

func TestQueuedSpeechIsBounded(t *testing.T) {
	h := start(t, patient)
	h.client(protocol.TextInput{Text: "question"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
	response := receive(t, h.responder)
	long := strings.Repeat("Word. ", maximumQueuedPhrases+10)
	for _, delta := range []string{long, "The end."} {
		if err := response.emit(delta); err != nil {
			t.Fatal(err)
		}
	}
	h.expect(
		protocol.ReplyDelta{Turn: 1, Text: long},
		protocol.Failure{Component: protocol.Synthesizer, Message: "The reply is too long to read aloud. The full reply is shown as text."},
		protocol.ReplyDelta{Turn: 1, Text: "The end."},
	)
	h.disconnect()
}

func TestSpeechAheadOfPlaybackIsBounded(t *testing.T) {
	h := start(t, patient)
	response, synthesis := h.speaking("One. Two. Three. ")
	synthesis.finish <- nil
	h.expect(protocol.SegmentEnd{Segment: 1})
	second := receive(t, h.synthesizer)
	_ = second.emit([]byte("b"))
	second.finish <- nil
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 2, Text: "Two."}, audio{2, "b"}, protocol.SegmentEnd{Segment: 2})
	response.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})
	if len(h.synthesizer) != 0 {
		t.Fatal("synthesized too far ahead")
	}
	h.client(protocol.PlaybackProgress{Segment: 1, Finished: true})
	if third := receive(t, h.synthesizer); third.text != "Three." {
		t.Fatalf("third phrase = %q", third.text)
	}
	h.disconnect()
}

func TestStalledSentenceIsSpoken(t *testing.T) {
	quick := patient
	quick.replyPause = 10 * time.Millisecond
	h := start(t, quick)
	_, synthesis := h.speaking("Let me check.")
	if synthesis.text != "Let me check." {
		t.Fatalf("phrase = %q", synthesis.text)
	}
	h.disconnect()
}

func TestFailuresAreReportedWithoutReplay(t *testing.T) {
	h := start(t, patient)
	response, synthesis := h.speaking("One. Two. ")
	synthesis.finish <- errors.New("secret detail")
	h.expect(
		protocol.SegmentEnd{Segment: 1},
		protocol.Failure{Component: protocol.Synthesizer, Message: "Speech output failed. The reply is shown as text."},
	)
	response.finish <- errors.New("secret detail")
	h.expect(
		protocol.Failure{Component: protocol.Responder, Message: "The reply failed. Your message may or may not have been acted on, and it was not sent again."},
		protocol.ReplyEnd{Turn: 1},
	)
	h.settle(2, protocol.PlaybackCancel{ThroughSegment: 1})
	if len(h.synthesizer) != 0 || len(h.responder) != 0 {
		t.Fatal("work was repeated")
	}
	h.disconnect()
}

func TestSplitPhrases(t *testing.T) {
	phrases, rest := splitPhrases("It is 3.5 km. Τι κάνεις; Then")
	if !reflect.DeepEqual(phrases, []string{"It is 3.5 km. ", "Τι κάνεις; "}) || rest != "Then" {
		t.Fatalf("%q, %q", phrases, rest)
	}
	phrases, rest = splitPhrases(strings.Repeat("λέξη ", 100))
	for _, phrase := range append(phrases, rest) {
		if length := len([]rune(phrase)); length > maximumPhraseRunes || !strings.HasSuffix(phrase, "λέξη ") {
			t.Fatalf("bad phrase of %d runes: %q", length, phrase)
		}
	}
}
