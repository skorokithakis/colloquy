package session

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"reflect"
	"regexp"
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
	failure     chan error
	closed      chan struct{}
}

func (f *fakeRecognizer) Open(context.Context) (provider.RecognitionStream, error) { return f, nil }
func (f *fakeRecognizer) SendAudio(context.Context, []byte) error                  { return nil }
func (f *fakeRecognizer) Close() error                                             { close(f.closed); return nil }
func (f *fakeRecognizer) Receive(ctx context.Context) (provider.Transcript, error) {
	select {
	case transcript := <-f.transcripts:
		return transcript, nil
	case err := <-f.failure:
		return provider.Transcript{}, err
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
	ctx     context.Context
	message string
	emit    func(string) error
	finish  chan error
}

type fakeResponder chan responseCall

func (f fakeResponder) Respond(ctx context.Context, message string, emit func(string) error) error {
	call := responseCall{ctx, message, emit, make(chan error)}
	f <- call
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
		recognizer:  &fakeRecognizer{make(chan provider.Transcript), make(chan error, 1), make(chan struct{})},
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

func (h *harness) expectNone() {
	h.t.Helper()
	select {
	case got := <-h.connection.out:
		h.t.Fatalf("unexpected frame %T %+v", got, got)
	case <-time.After(50 * time.Millisecond):
	}
}

func (h *harness) expectWithoutResumes(wanted ...any) {
	h.t.Helper()
	for _, want := range wanted {
		for {
			got := receive[any](h.t, h.connection.out)
			if _, ok := got.(protocol.PlaybackResume); ok {
				continue
			}
			if !reflect.DeepEqual(got, want) {
				h.t.Fatalf("got %T %+v, want %T %+v", got, got, want, want)
			}
			break
		}
	}
}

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

func (h *harness) failRecognition(err error) {
	h.recognizer.failure <- err
}

func (h *harness) expectNoResponse() {
	h.t.Helper()
	select {
	case call := <-h.responder:
		h.t.Fatalf("responder called concurrently with %q", call.message)
	case <-time.After(50 * time.Millisecond):
	}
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
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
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
	response, _ := h.speaking("One. ")
	h.speechStarted()
	h.hear("wait", false)
	h.expect(protocol.Transcript{Provisional: "wait"}, protocol.PlaybackCancel{ThroughSegment: 1})
	time.Sleep(2 * quick.speechLimit)
	response.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	// A typed turn is answered while the user is still talking.
	response = h.settle(2)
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
	first := receive(t, h.responder)
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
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
	if first.message != "held 1" {
		t.Fatalf("first = %q", first.message)
	}
	h.expectNoResponse()
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	second := receive(t, h.responder)
	if second.message != "held 2" {
		t.Fatalf("second = %q", second.message)
	}
	h.expectNoResponse()
	// A failure must not hold up later messages.
	second.finish <- errors.New("unreachable")
	h.expect(
		protocol.Failure{Component: protocol.Responder, Message: "The reply failed. Your message may or may not have been acted on, and it was not sent again."},
		protocol.ReplyEnd{Turn: 2},
		protocol.ReplySpoken{Turn: 2},
	)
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

func TestReplySpokenWaitsForAllAudio(t *testing.T) {
	h := start(t, patient)
	h.client(protocol.TextInput{Text: "question"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
	response := receive(t, h.responder)
	if err := response.emit("One. Two. "); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "One. Two. "})
	first := receive(t, h.synthesizer)
	if err := first.emit([]byte("a1")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: "One."}, audio{1, "a1"})
	response.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.expectNone()

	first.finish <- nil
	h.expect(protocol.SegmentEnd{Segment: 1})
	second := receive(t, h.synthesizer)
	if second.text != "Two." {
		t.Fatalf("second phrase = %q", second.text)
	}
	if err := second.emit([]byte("a2")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 2, Text: "Two."}, audio{2, "a2"})
	second.finish <- nil
	h.expect(protocol.SegmentEnd{Segment: 2})

	h.client(protocol.PlaybackProgress{Segment: 1, Finished: true})
	h.expectNone()
	h.client(protocol.PlaybackProgress{Segment: 2, Finished: true})
	h.expect(protocol.ReplySpoken{Turn: 1})
	// A repeated finish report must not repeat reply.spoken.
	h.client(protocol.PlaybackProgress{Segment: 2, Finished: true})
	h.expectNone()
	h.disconnect()
}

func TestReplySpokenAfterPlaybackCancel(t *testing.T) {
	h := start(t, patient)
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	response, synthesis := h.speaking("One. ")
	synthesis.finish <- nil
	h.expect(protocol.SegmentEnd{Segment: 1})
	response.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.expectNone()

	h.speechStarted()
	h.hear("stop", false)
	h.expect(
		protocol.Transcript{Provisional: "stop"},
		protocol.PlaybackCancel{ThroughSegment: 1},
		protocol.ReplySpoken{Turn: 1},
	)
	h.disconnect()
}

func TestReplySpokenForTurnsWithoutAudio(t *testing.T) {
	t.Run("empty reply", func(t *testing.T) {
		h := start(t, patient)
		h.client(protocol.TextInput{Text: "question"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
		response := receive(t, h.responder)
		response.finish <- nil
		h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
		h.disconnect()
	})

	t.Run("failure", func(t *testing.T) {
		h := start(t, patient)
		h.client(protocol.TextInput{Text: "question"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
		response := receive(t, h.responder)
		response.finish <- errors.New("unreachable")
		h.expect(
			protocol.Failure{Component: protocol.Responder, Message: replyFailureMessage},
			protocol.ReplyEnd{Turn: 1},
			protocol.ReplySpoken{Turn: 1},
		)
		h.disconnect()
	})

	t.Run("muted reply", func(t *testing.T) {
		h := start(t, patient)
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.responder)
		h.client(protocol.TextInput{Text: "second"})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
		if err := first.emit("One. "); err != nil {
			t.Fatal(err)
		}
		h.expect(protocol.ReplyDelta{Turn: 1, Text: "One. "})
		if len(h.synthesizer) != 0 {
			t.Fatal("muted reply was synthesized")
		}
		first.finish <- nil
		h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
		h.disconnect()
	})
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

func TestTurnLatencyLogs(t *testing.T) {
	check := func(t *testing.T, output string, speech bool) {
		t.Helper()
		pattern := `turn 1: submit_to_reply=\d+ms reply_to_phrase=\d+ms phrase_to_audio=\d+ms`
		if speech {
			pattern = `turn 1: speech_to_submit=\d+ms submit_to_reply=\d+ms reply_to_phrase=\d+ms phrase_to_audio=\d+ms`
		} else if strings.Contains(output, "speech_to_submit") {
			t.Errorf("typed turn logged speech timing: %q", output)
		}
		if matched, err := regexp.MatchString(pattern, output); err != nil || !matched {
			t.Fatalf("log = %q, want match for %s", output, pattern)
		}
	}

	t.Run("typed", func(t *testing.T) {
		var logged bytes.Buffer
		log.SetOutput(&logged)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		h := start(t, patient)
		h.speaking("One. ")
		h.disconnect()
		output := logged.String()
		check(t, output, false)
		for _, secret := range []string{"question", "One."} {
			if strings.Contains(output, secret) {
				t.Errorf("log quotes %q: %q", secret, output)
			}
		}
	})

	t.Run("speech", func(t *testing.T) {
		var logged bytes.Buffer
		log.SetOutput(&logged)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		h := start(t, patient)
		h.client(protocol.Microphone{PCM: []byte{0, 0}})
		h.hear("spoken words", true)
		h.expect(
			protocol.Transcript{Stable: "spoken words"},
			protocol.TurnSubmitted{Turn: 1, Text: "spoken words", Source: protocol.Speech},
		)
		response := receive(t, h.responder)
		if err := response.emit("Spoken reply. "); err != nil {
			t.Fatal(err)
		}
		h.expect(protocol.ReplyDelta{Turn: 1, Text: "Spoken reply. "})
		synthesis := receive(t, h.synthesizer)
		if err := synthesis.emit([]byte("a1")); err != nil {
			t.Fatal(err)
		}
		h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: strings.TrimSpace(synthesis.text)}, audio{1, "a1"})
		h.disconnect()
		output := logged.String()
		check(t, output, true)
		for _, secret := range []string{"spoken words", "Spoken reply."} {
			if strings.Contains(output, secret) {
				t.Errorf("log quotes %q: %q", secret, output)
			}
		}
	})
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
	h.settle(2, protocol.PlaybackCancel{ThroughSegment: 1}, protocol.ReplySpoken{Turn: 1})
	if len(h.synthesizer) != 0 || len(h.responder) != 0 {
		t.Fatal("work was repeated")
	}
	h.disconnect()
}

func TestSynthesisFailureBeforeAudioFinishesEndedReply(t *testing.T) {
	h := start(t, patient)
	h.client(protocol.TextInput{Text: "question"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
	response := receive(t, h.responder)
	if err := response.emit("One. Two. "); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "One. Two. "})
	synthesis := receive(t, h.synthesizer)
	response.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})
	synthesis.finish <- errors.New("secret detail")
	h.expect(
		protocol.Failure{Component: protocol.Synthesizer, Message: "Speech output failed. The reply is shown as text."},
		protocol.ReplySpoken{Turn: 1},
	)
	h.expectNone()
	if len(h.synthesizer) != 0 {
		t.Fatal("queued phrase was not dropped")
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

func TestGraceHoldsSpeech(t *testing.T) {
	const grace = 300 * time.Millisecond
	h := start(t, timing{quietGrace: time.Second, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	started := time.Now()
	h.hear("held", true)
	h.expect(protocol.Transcript{Stable: "held"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "held", Source: protocol.Speech})
	if elapsed := time.Since(started); elapsed < grace {
		t.Fatalf("submitted after %v, before grace %v", elapsed, grace)
	}
	if response := receive(t, h.responder); response.message != "held" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestZeroGraceSubmitsImmediately(t *testing.T) {
	h := start(t, timing{quietGrace: time.Second, speechLimit: time.Hour, replyPause: time.Hour})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("now", true)
	h.expect(
		protocol.Transcript{Stable: "now"},
		protocol.TurnSubmitted{Turn: 1, Text: "now", Source: protocol.Speech},
	)
	if response := receive(t, h.responder); response.message != "now" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGraceResumeDelaysAndMergesOnce(t *testing.T) {
	const grace = 400 * time.Millisecond
	h := start(t, timing{quietGrace: time.Second, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("first", true)
	h.expect(protocol.Transcript{Stable: "first"})
	h.speechStarted()
	// Delayed recognition: wait beyond the original grace before the next words.
	time.Sleep(grace + 200*time.Millisecond)
	h.hear("second", false)
	h.expect(protocol.Transcript{Stable: "first", Provisional: "second"})
	mergedAt := time.Now()
	h.hear("second", true)
	h.expect(protocol.Transcript{Stable: "first second"})
	h.hear("second", true) // Repeated boundary must not merge again.
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first second", Source: protocol.Speech})
	if elapsed := time.Since(mergedAt); elapsed < grace {
		t.Fatalf("merged turn submitted after %v, before restarted grace %v", elapsed, grace)
	}
	if response := receive(t, h.responder); response.message != "first second" {
		t.Fatalf("message = %q", response.message)
	}
	if len(h.connection.out) != 0 {
		t.Fatalf("unexpected extra frame %+v", <-h.connection.out)
	}
	h.disconnect()
}

func TestGraceConsecutiveEndpointsMergeOnce(t *testing.T) {
	const grace = 300 * time.Millisecond
	h := start(t, timing{quietGrace: time.Second, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("one", true)
	h.expect(protocol.Transcript{Stable: "one"})
	mergedAt := time.Now()
	h.hear("two", true)
	h.expect(protocol.Transcript{Stable: "one two"})
	h.hear("two", true) // Repeated boundary must not duplicate the part.
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "one two", Source: protocol.Speech})
	if elapsed := time.Since(mergedAt); elapsed < grace {
		t.Fatalf("merged turn submitted after %v, before restarted grace %v", elapsed, grace)
	}
	if response := receive(t, h.responder); response.message != "one two" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGraceNoiseDoesNotStrandOrClearPending(t *testing.T) {
	const grace = 400 * time.Millisecond
	h := start(t, timing{quietGrace: 100 * time.Millisecond, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("held", true)
	h.expect(protocol.Transcript{Stable: "held"})
	// Local noise interrupts the hold, then resolves without any words.
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{})
	// Recognition noise while the hold is running neither clears nor strands it.
	h.hear("", false)
	h.hear("", true)
	h.expect(protocol.Transcript{Stable: "held"}, protocol.Transcript{Stable: "held"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "held", Source: protocol.Speech})
	if response := receive(t, h.responder); response.message != "held" {
		t.Fatalf("message = %q", response.message)
	}
	if len(h.connection.out) != 0 {
		t.Fatalf("unexpected extra frame %+v", <-h.connection.out)
	}
	h.disconnect()
}

func TestGraceNoiseAfterMergedContinuationKeepsSpeech(t *testing.T) {
	const grace = 500 * time.Millisecond
	h := start(t, timing{quietGrace: time.Second, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("first", true)
	h.expect(protocol.Transcript{Stable: "first"})
	h.speechStarted()
	h.hear("second", false)
	h.expect(protocol.Transcript{Stable: "first", Provisional: "second"})
	h.hear("second", true)
	h.expect(protocol.Transcript{Stable: "first second"})
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{})
	h.hear("", false)
	h.hear("", true)
	h.expect(protocol.Transcript{Stable: "first second"}, protocol.Transcript{Stable: "first second"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first second", Source: protocol.Speech})
	if response := receive(t, h.responder); response.message != "first second" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGraceWithdrawnContinuationDoesNotStrand(t *testing.T) {
	const grace = 300 * time.Millisecond
	h := start(t, timing{quietGrace: time.Second, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	started := time.Now()
	h.hear("first", true)
	h.expect(protocol.Transcript{Stable: "first"})
	h.speechStarted()
	h.hear("partial", false)
	h.expect(protocol.Transcript{Stable: "first", Provisional: "partial"})
	h.hear("", false)
	h.expect(protocol.Transcript{Stable: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Speech})
	if elapsed := time.Since(started); elapsed < grace {
		t.Fatalf("submitted after %v, before endpoint grace %v", elapsed, grace)
	}
	if response := receive(t, h.responder); response.message != "first" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestRecognitionFailureSubmitsPendingSpeech(t *testing.T) {
	cases := []struct {
		name         string
		continuation string
		want         string
	}{
		{"after resume", "", "first"},
		{"after partial continuation", "partial", "first"},
		{"after merged continuation", "merged", "first partial"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			held := patient
			held.turnGrace = time.Hour
			h := start(t, held)
			h.client(protocol.Microphone{PCM: []byte{0, 0}})
			h.hear("first", true)
			h.expect(protocol.Transcript{Stable: "first"})
			h.speechStarted()
			switch test.continuation {
			case "partial":
				h.hear("partial", false)
				h.expect(protocol.Transcript{Stable: "first", Provisional: "partial"})
			case "merged":
				h.hear("partial", false)
				h.expect(protocol.Transcript{Stable: "first", Provisional: "partial"})
				h.hear("partial", true)
				h.expect(protocol.Transcript{Stable: "first partial"})
			}
			h.failRecognition(errors.New("stream lost"))
			h.expect(
				protocol.TurnSubmitted{Turn: 1, Text: test.want, Source: protocol.Speech},
				protocol.PlaybackResume{},
				protocol.Transcript{},
				protocol.Failure{Component: protocol.Recognizer, Message: "Speech recognition stopped. Restart the session to use the microphone again."},
			)
			if response := receive(t, h.responder); response.message != test.want {
				t.Fatalf("message = %q", response.message)
			}
			h.disconnect()
		})
	}
}

func TestDisconnectDropsQueuedResponses(t *testing.T) {
	h := start(t, patient)
	for turn, text := range []string{"first", "second", "third"} {
		h.client(protocol.TextInput{Text: text})
		h.expect(protocol.TurnSubmitted{Turn: uint32(turn + 1), Text: text, Source: protocol.Typed})
	}
	first := receive(t, h.responder)
	if first.message != "first" {
		t.Fatalf("first = %q", first.message)
	}
	h.disconnect()
	if first.ctx.Err() == nil {
		t.Fatal("active response was not cancelled")
	}
	select {
	case call := <-h.responder:
		t.Fatalf("queued response ran after disconnect: %q", call.message)
	default:
	}
	if len(h.responder) != 0 {
		t.Fatal("queued responses remain")
	}
}

func TestDisconnectDiscardsPendingSpeech(t *testing.T) {
	held := patient
	held.turnGrace = time.Hour
	h := start(t, held)
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("pending", true)
	h.expect(protocol.Transcript{Stable: "pending"})
	h.disconnect()
	if len(h.responder) != 0 {
		t.Fatal("pending speech was submitted after disconnect")
	}
	if len(h.connection.out) != 0 {
		t.Fatalf("unexpected frame after disconnect: %+v", <-h.connection.out)
	}
}

func TestQueuedReplyIsMutedByInterruption(t *testing.T) {
	h := start(t, patient)
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	first, _ := h.speaking("One. ")
	h.client(protocol.TextInput{Text: "second"})
	h.expect(
		protocol.PlaybackCancel{ThroughSegment: 1},
		protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed},
	)
	h.speechStarted()
	h.hear("stop", false)
	h.expect(protocol.Transcript{Provisional: "stop"})
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	second := receive(t, h.responder)
	if second.message != "second" {
		t.Fatalf("second = %q", second.message)
	}
	if err := second.emit("Queued reply. "); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Queued reply. "})
	if len(h.synthesizer) != 0 {
		t.Fatal("queued obsolete reply was synthesized")
	}
	h.disconnect()
}

func TestGraceDelayedFirstEndpointAndContinuationPastGrace(t *testing.T) {
	const grace = 300 * time.Millisecond
	h := start(t, timing{quietGrace: time.Hour, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	// The local detector restarts before the recognizer ends the first utterance.
	h.speechStarted()
	h.hear("first", true)
	h.expect(protocol.Transcript{Stable: "first"})
	time.Sleep(grace + 150*time.Millisecond)
	// Recognition of the continuation also arrives after the original grace.
	h.hear("second", false)
	h.expect(protocol.Transcript{Stable: "first", Provisional: "second"})
	time.Sleep(grace + 150*time.Millisecond)
	h.hear("second", true)
	mergedAt := time.Now()
	h.expect(protocol.Transcript{Stable: "first second"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first second", Source: protocol.Speech})
	if elapsed := time.Since(mergedAt); elapsed < grace {
		t.Fatalf("merged turn submitted after %v, before grace %v", elapsed, grace)
	}
	if response := receive(t, h.responder); response.message != "first second" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGraceNoiseTimeoutDoesNotStrand(t *testing.T) {
	const grace = 300 * time.Millisecond
	h := start(t, timing{quietGrace: time.Hour, speechLimit: 50 * time.Millisecond, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("held", true)
	h.expect(protocol.Transcript{Stable: "held"})
	// Continuous local noise never sends speech.ended and yields no words.
	h.speechStarted()
	h.expect(protocol.PlaybackResume{})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "held", Source: protocol.Speech})
	if response := receive(t, h.responder); response.message != "held" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGraceSpeechEndedFallbackDoesNotStrand(t *testing.T) {
	const grace = 300 * time.Millisecond
	h := start(t, timing{quietGrace: 50 * time.Millisecond, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("held", true)
	h.expect(protocol.Transcript{Stable: "held"})
	// Local speech ends with no recognized continuation words.
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "held", Source: protocol.Speech})
	if response := receive(t, h.responder); response.message != "held" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestHeldSpeechTypedFlushWaitsBehindActiveReply(t *testing.T) {
	held := patient
	held.turnGrace = time.Hour
	h := start(t, held)
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	first, _ := h.speaking("One. ")
	h.hear("spoken", true)
	h.expect(protocol.Transcript{Stable: "spoken"}, protocol.PlaybackCancel{ThroughSegment: 1})
	h.client(protocol.TextInput{Text: "typed"})
	h.expect(
		protocol.TurnSubmitted{Turn: 2, Text: "spoken", Source: protocol.Speech},
		protocol.TurnSubmitted{Turn: 3, Text: "typed", Source: protocol.Typed},
	)
	h.expectNoResponse()
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	spoken := receive(t, h.responder)
	if spoken.message != "spoken" {
		t.Fatalf("spoken message = %q", spoken.message)
	}
	h.expectNoResponse()
	spoken.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.ReplySpoken{Turn: 2})
	typed := receive(t, h.responder)
	if typed.message != "typed" {
		t.Fatalf("typed message = %q", typed.message)
	}
	typed.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 3}, protocol.ReplySpoken{Turn: 3})
	h.disconnect()
}

func TestGracePartialBeforeFirstEndpointAfterFallbackSubmitsOnce(t *testing.T) {
	const quiet = 200 * time.Millisecond
	const grace = 150 * time.Millisecond
	h := start(t, timing{quietGrace: quiet, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	h.speechStarted()
	h.hear("part", false)
	h.expect(protocol.Transcript{Provisional: "part"})
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{}, protocol.PlaybackResume{})
	// The quiet fallback expires while the partial text is still present.
	time.Sleep(quiet + 200*time.Millisecond)
	h.hear("part", true)
	h.expect(
		protocol.Transcript{Stable: "part"},
		protocol.TurnSubmitted{Turn: 1, Text: "part", Source: protocol.Speech},
	)
	if response := receive(t, h.responder); response.message != "part" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGraceRecognizedContinuationWaitsAfterFallback(t *testing.T) {
	const quiet = 200 * time.Millisecond
	const grace = 150 * time.Millisecond
	h := start(t, timing{quietGrace: quiet, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("first", true)
	h.expect(protocol.Transcript{Stable: "first"})
	h.speechStarted()
	h.hear("part", false)
	h.expect(protocol.Transcript{Stable: "first", Provisional: "part"})
	h.client(protocol.SpeechEnded{})
	h.expect(protocol.PlaybackResume{})
	// The quiet fallback expires, but recognized continuation text keeps the
	// held first part waiting for its endpoint.
	time.Sleep(quiet + 200*time.Millisecond)
	h.hear("part", true)
	h.expect(
		protocol.Transcript{Stable: "first part"},
		protocol.TurnSubmitted{Turn: 1, Text: "first part", Source: protocol.Speech},
	)
	if response := receive(t, h.responder); response.message != "first part" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGraceOverlapsQuietFallback(t *testing.T) {
	cases := []struct {
		name  string
		grace time.Duration
		quiet time.Duration
	}{
		{"grace longer", 700 * time.Millisecond, 300 * time.Millisecond},
		{"quiet longer", 300 * time.Millisecond, 700 * time.Millisecond},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			h := start(t, timing{quietGrace: test.quiet, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: test.grace})
			h.client(protocol.Microphone{PCM: []byte{0, 0}})
			started := time.Now()
			h.hear("held", true)
			h.expect(protocol.Transcript{Stable: "held"})
			h.speechStarted()
			h.client(protocol.SpeechEnded{})
			resumed, submitted := false, false
			for range 2 {
				switch frame := receive[any](t, h.connection.out).(type) {
				case protocol.PlaybackResume:
					resumed = true
				case protocol.TurnSubmitted:
					if frame.Turn != 1 || frame.Text != "held" || frame.Source != protocol.Speech {
						t.Fatalf("turn = %+v", frame)
					}
					submitted = true
				default:
					t.Fatalf("unexpected frame %+v", frame)
				}
			}
			if !resumed || !submitted {
				t.Fatalf("resumed %t, submitted %t", resumed, submitted)
			}
			elapsed := time.Since(started)
			lower := max(test.grace, test.quiet)
			if elapsed < lower {
				t.Fatalf("submitted after %v, before %v", elapsed, lower)
			}
			limit := lower + min(test.grace, test.quiet)/2
			if elapsed >= limit {
				t.Fatalf("submitted after %v, grace and quiet fallback stacked; want under %v", elapsed, limit)
			}
			if response := receive(t, h.responder); response.message != "held" {
				t.Fatalf("message = %q", response.message)
			}
			h.disconnect()
		})
	}
}

func TestGraceThirdFragmentBeforeDelayedSecondEndpoint(t *testing.T) {
	const grace = 300 * time.Millisecond
	h := start(t, timing{quietGrace: time.Hour, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	h.hear("first", true)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first"})
	h.speechStarted()
	h.hear("second", false)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first", Provisional: "second"})
	h.client(protocol.SpeechEnded{})
	// The third fragment starts before the delayed endpoint for the second.
	h.speechStarted()
	h.hear("second", true)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first second"})
	// The renewed grace passes while the third continuation is still unresolved.
	time.Sleep(grace + 150*time.Millisecond)
	h.hear("third", false)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first second", Provisional: "third"})
	mergedAt := time.Now()
	h.hear("third", true)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first second third"})
	h.expectWithoutResumes(protocol.TurnSubmitted{Turn: 1, Text: "first second third", Source: protocol.Speech})
	if elapsed := time.Since(mergedAt); elapsed < grace {
		t.Fatalf("merged turn submitted after %v, before grace %v", elapsed, grace)
	}
	if response := receive(t, h.responder); response.message != "first second third" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGraceDelayedEndpointPreservesThirdQuietDeadline(t *testing.T) {
	const grace = 300 * time.Millisecond
	const quiet = 700 * time.Millisecond
	h := start(t, timing{quietGrace: quiet, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("first", true)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first"})
	h.speechStarted()
	h.hear("second", false)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first", Provisional: "second"})
	h.client(protocol.SpeechEnded{})
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	quietAt := time.Now()
	time.Sleep(600 * time.Millisecond)
	h.hear("second", true)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first second"})
	h.expectWithoutResumes(protocol.TurnSubmitted{Turn: 1, Text: "first second", Source: protocol.Speech})
	elapsed := time.Since(quietAt)
	if elapsed < 800*time.Millisecond || elapsed >= 1100*time.Millisecond {
		t.Fatalf("submitted %v after third quiet, want near 900ms", elapsed)
	}
	if response := receive(t, h.responder); response.message != "first second" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}

func TestGracePartialFallbackExpiryAfterEarlierRestart(t *testing.T) {
	const grace = 300 * time.Millisecond
	const quiet = 200 * time.Millisecond
	h := start(t, timing{quietGrace: quiet, speechLimit: time.Hour, replyPause: time.Hour, turnGrace: grace})
	h.client(protocol.Microphone{PCM: []byte{0, 0}})
	h.hear("first", true)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first"})
	h.speechStarted()
	h.hear("second", false)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first", Provisional: "second"})
	h.client(protocol.SpeechEnded{})
	h.speechStarted()
	h.client(protocol.SpeechEnded{})
	// The quiet fallback expires while the recognized partial text is present.
	time.Sleep(quiet + 150*time.Millisecond)
	mergedAt := time.Now()
	h.hear("second", true)
	h.expectWithoutResumes(protocol.Transcript{Stable: "first second"})
	h.expectWithoutResumes(protocol.TurnSubmitted{Turn: 1, Text: "first second", Source: protocol.Speech})
	if elapsed := time.Since(mergedAt); elapsed < grace {
		t.Fatalf("submitted after %v, before renewed grace %v", elapsed, grace)
	}
	if response := receive(t, h.responder); response.message != "first second" {
		t.Fatalf("message = %q", response.message)
	}
	h.disconnect()
}
