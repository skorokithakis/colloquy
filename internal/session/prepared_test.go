package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"colloquy/internal/protocol"
	"colloquy/internal/provider"
)

type fakePrepared struct {
	calls     chan synthesisCall
	closed    chan struct{}
	closeOnce sync.Once
}

func (p *fakePrepared) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	call := synthesisCall{ctx, text, emit, make(chan error)}
	p.calls <- call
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

func (p *fakePrepared) Close() {
	p.closeOnce.Do(func() { close(p.closed) })
}

type fakePreparingSynthesizer struct {
	prepared chan *fakePrepared
	direct   chan synthesisCall
}

func newFakePreparingSynthesizer() *fakePreparingSynthesizer {
	return &fakePreparingSynthesizer{
		prepared: make(chan *fakePrepared, 10),
		direct:   make(chan synthesisCall, 10),
	}
}

func (f *fakePreparingSynthesizer) Prepare(context.Context) provider.PreparedSynthesizer {
	p := &fakePrepared{calls: make(chan synthesisCall, 10), closed: make(chan struct{})}
	f.prepared <- p
	return p
}

func (f *fakePreparingSynthesizer) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	call := synthesisCall{ctx, text, emit, make(chan error)}
	f.direct <- call
	select {
	case err := <-call.finish:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestPreparedConnectionUsedForNextPhraseAndClosedUnused(t *testing.T) {
	synthesizer := newFakePreparingSynthesizer()
	connection := &fakeConnection{make(chan protocol.ClientMessage), make(chan any, 100)}
	recognizer := &fakeRecognizer{make(chan provider.Transcript), make(chan error, 1), make(chan struct{})}
	responder := make(fakeResponder, 10)
	done := make(chan error, 1)
	timing := patient
	timing.readyLifetime = defaultTiming.readyLifetime
	run := newSessionFunc(recognizer, synthesizer, responder, timing)
	go func() { done <- run(context.Background(), connection) }()
	if got := receive(t, connection.out); got != (protocol.Ready{}) {
		t.Fatalf("got %+v, want session.ready", got)
	}

	connection.in <- protocol.TextInput{Text: "question"}
	if got := receive(t, connection.out); got != (protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed}) {
		t.Fatalf("got %+v, want turn submission", got)
	}
	prepared := receive(t, synthesizer.prepared)
	response := receive(t, responder)
	if err := response.emit("One. "); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, connection.out); got != (protocol.ReplyDelta{Turn: 1, Text: "One. "}) {
		t.Fatalf("got %+v, want reply delta", got)
	}
	call := receive(t, prepared.calls)
	if call.text != "One." {
		t.Fatalf("prepared synthesizer spoke %q", call.text)
	}
	select {
	case direct := <-synthesizer.direct:
		t.Fatalf("shared synthesizer used while prepared connection was held: %+v", direct)
	default:
	}
	if err := call.emit([]byte("a1")); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, connection.out); got != (protocol.SegmentStart{Turn: 1, Segment: 1, Text: "One."}) {
		t.Fatalf("got %+v, want segment start", got)
	}
	if got := receive(t, connection.out); got != (audio{1, "a1"}) {
		t.Fatalf("got %+v, want audio", got)
	}
	call.finish <- nil
	if got := receive(t, connection.out); got != (protocol.SegmentEnd{Segment: 1}) {
		t.Fatalf("got %+v, want segment end", got)
	}
	response.finish <- nil
	if got := receive(t, connection.out); got != (protocol.ReplyEnd{Turn: 1}) {
		t.Fatalf("got %+v, want reply end", got)
	}
	connection.in <- protocol.PlaybackProgress{Segment: 1, Finished: true}
	if got := receive(t, connection.out); got != (protocol.ReplySpoken{Turn: 1}) {
		t.Fatalf("got %+v, want reply spoken", got)
	}

	connection.in <- protocol.TextInput{Text: "second"}
	if got := receive(t, connection.out); got != (protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed}) {
		t.Fatalf("got %+v, want turn submission", got)
	}
	unused := receive(t, synthesizer.prepared)
	select {
	case <-prepared.closed:
		t.Fatal("spent prepared connection was closed")
	default:
	}

	close(connection.in)
	if err := receive(t, done); !errors.Is(err, errDisconnected) {
		t.Fatalf("session returned %v", err)
	}
	select {
	case <-unused.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("unused prepared connection was not closed when the session ended")
	}
}

func TestUnusedPreparedConnectionExpiresAndIsPreparedAgain(t *testing.T) {
	synthesizer := newFakePreparingSynthesizer()
	connection := &fakeConnection{make(chan protocol.ClientMessage), make(chan any, 100)}
	recognizer := &fakeRecognizer{make(chan provider.Transcript), make(chan error, 1), make(chan struct{})}
	responder := make(fakeResponder, 10)
	done := make(chan error, 1)
	timing := patient
	timing.readyLifetime = 20 * time.Millisecond
	run := newSessionFunc(recognizer, synthesizer, responder, timing)
	go func() { done <- run(context.Background(), connection) }()
	if got := receive(t, connection.out); got != (protocol.Ready{}) {
		t.Fatalf("got %+v, want session.ready", got)
	}

	connection.in <- protocol.TextInput{Text: "question"}
	if got := receive(t, connection.out); got != (protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed}) {
		t.Fatalf("got %+v, want turn submission", got)
	}
	prepared := receive(t, synthesizer.prepared)
	select {
	case <-prepared.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("unused prepared connection was not closed after its lifetime")
	}

	connection.in <- protocol.TextInput{Text: "second"}
	if got := receive(t, connection.out); got != (protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed}) {
		t.Fatalf("got %+v, want turn submission", got)
	}
	next := receive(t, synthesizer.prepared)
	if next == prepared {
		t.Fatal("expired prepared connection was prepared again")
	}
	select {
	case <-next.closed:
		t.Fatal("new prepared connection was closed early")
	default:
	}

	close(connection.in)
	if err := receive(t, done); !errors.Is(err, errDisconnected) {
		t.Fatalf("session returned %v", err)
	}
	select {
	case <-next.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("unused prepared connection was not closed when the session ended")
	}
}

func TestExpiredPreparedConnectionFallsBackToSharedSynthesizer(t *testing.T) {
	synthesizer := newFakePreparingSynthesizer()
	connection := &fakeConnection{make(chan protocol.ClientMessage), make(chan any, 100)}
	recognizer := &fakeRecognizer{make(chan provider.Transcript), make(chan error, 1), make(chan struct{})}
	responder := make(fakeResponder, 10)
	done := make(chan error, 1)
	timing := patient
	timing.readyLifetime = 0
	run := newSessionFunc(recognizer, synthesizer, responder, timing)
	go func() { done <- run(context.Background(), connection) }()
	if got := receive(t, connection.out); got != (protocol.Ready{}) {
		t.Fatalf("got %+v, want session.ready", got)
	}

	connection.in <- protocol.TextInput{Text: "question"}
	if got := receive(t, connection.out); got != (protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed}) {
		t.Fatalf("got %+v, want turn submission", got)
	}
	prepared := receive(t, synthesizer.prepared)
	response := receive(t, responder)
	if err := response.emit("One. "); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, connection.out); got != (protocol.ReplyDelta{Turn: 1, Text: "One. "}) {
		t.Fatalf("got %+v, want reply delta", got)
	}
	call := receive(t, synthesizer.direct)
	if call.text != "One." {
		t.Fatalf("shared synthesizer spoke %q", call.text)
	}
	select {
	case <-prepared.closed:
	default:
		t.Fatal("expired prepared connection was not closed")
	}
	select {
	case unexpected := <-prepared.calls:
		t.Fatalf("expired prepared connection spoke %q", unexpected.text)
	default:
	}

	close(connection.in)
	if err := receive(t, done); !errors.Is(err, errDisconnected) {
		t.Fatalf("session returned %v", err)
	}
}
