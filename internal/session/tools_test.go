package session

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"colloquy/internal/protocol"
	"colloquy/internal/provider"
)

type toolResponseCall struct {
	ctx     context.Context
	request provider.Request
	emit    func(provider.ResponseEvent) error
	finish  chan error
}

type fakeToolResponder struct {
	calls chan toolResponseCall
}

func newFakeToolResponder() *fakeToolResponder {
	return &fakeToolResponder{calls: make(chan toolResponseCall, 10)}
}

func (f *fakeToolResponder) Respond(context.Context, string, func(string) error) error {
	return errors.New("serial Respond was used")
}

func (f *fakeToolResponder) RespondRequest(ctx context.Context, request provider.Request, emit func(provider.ResponseEvent) error) error {
	call := toolResponseCall{ctx, request, emit, make(chan error)}
	f.calls <- call
	select {
	case err := <-call.finish:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type toolHarness struct {
	t           *testing.T
	connection  *fakeConnection
	recognizer  *fakeRecognizer
	synthesizer fakeSynthesizer
	responder   *fakeToolResponder
	done        chan error
}

func startTools(t *testing.T) *toolHarness {
	t.Helper()
	responder := newFakeToolResponder()
	h := &toolHarness{
		t:           t,
		connection:  &fakeConnection{make(chan protocol.ClientMessage), make(chan any, 100)},
		recognizer:  &fakeRecognizer{make(chan provider.Transcript), make(chan error, 1), make(chan struct{})},
		synthesizer: make(fakeSynthesizer, 10),
		responder:   responder,
		done:        make(chan error, 1),
	}
	run := newSessionFunc(h.recognizer, h.synthesizer, responder, patient)
	go func() { h.done <- run(context.Background(), h.connection) }()
	h.expect(protocol.Ready{})
	return h
}

func (h *toolHarness) expect(wanted ...any) {
	h.t.Helper()
	for _, want := range wanted {
		if got := receive(h.t, h.connection.out); !reflect.DeepEqual(got, want) {
			h.t.Fatalf("got %T %+v, want %T %+v", got, got, want, want)
		}
	}
}

func (h *toolHarness) client(message protocol.ClientMessage) {
	h.connection.in <- message
}

func (h *toolHarness) disconnect() {
	h.t.Helper()
	close(h.connection.in)
	if err := receive(h.t, h.done); !errors.Is(err, errDisconnected) {
		h.t.Fatalf("session returned %v", err)
	}
}

func testTools() []provider.ToolDefinition {
	return []provider.ToolDefinition{
		{
			Type: "function",
			Function: provider.FunctionDefinition{
				Name:        "get_current_time",
				Description: "Get the current time.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
			},
		},
		{
			Type: "function",
			Function: provider.FunctionDefinition{
				Name:        "get_window_size",
				Description: "Get the window size.",
				Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
			},
		},
	}
}

func TestToolsForwardedAndToolContinuation(t *testing.T) {
	h := startTools(t)
	tools := testTools()
	h.client(protocol.ToolsDeclare{Tools: tools})
	h.client(protocol.TextInput{Text: "what time is it"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "what time is it", Source: protocol.Typed})
	first := receive(t, h.responder.calls)
	if first.request.Text != "what time is it" || !reflect.DeepEqual(first.request.Tools, tools) {
		t.Fatalf("first request = %+v", first.request)
	}
	if len(first.request.ToolCalls) != 0 || len(first.request.ToolResults) != 0 {
		t.Fatalf("unexpected continuation fields: %+v", first.request)
	}
	if err := first.emit(provider.ResponseEvent{Text: "Checking. "}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Checking. "})
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	if err := first.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})
	synthesis := receive(t, h.synthesizer)
	if synthesis.text != "Checking." {
		t.Fatalf("synthesized %q", synthesis.text)
	}
	if err := synthesis.emit([]byte("a")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: "Checking."}, audio{1, "a"})

	results := []provider.ToolResult{{ID: "call_1", Content: "12:34"}}
	h.client(protocol.ToolResults{Results: results})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "", Source: protocol.Tool})
	if synthesis.ctx.Err() != nil {
		t.Fatal("tool continuation interrupted preceding speech")
	}
	second := receive(t, h.responder.calls)
	want := provider.Request{Tools: tools, ToolCalls: calls, ToolResults: results}
	if !reflect.DeepEqual(second.request, want) {
		t.Fatalf("continuation request = %+v, want %+v", second.request, want)
	}
	if err := second.emit(provider.ResponseEvent{Text: "It is 12:34."}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "It is 12:34."})
	second.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.disconnect()
}

func TestToolContinuationPreservesSpokenTextAndQueuedAudio(t *testing.T) {
	h := startTools(t)
	tools := testTools()
	h.client(protocol.ToolsDeclare{Tools: tools})
	h.client(protocol.TextInput{Text: "question"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
	call := receive(t, h.responder.calls)
	if err := call.emit(provider.ResponseEvent{Text: "One. Two. "}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "One. Two. "})
	firstSynthesis := receive(t, h.synthesizer)
	if firstSynthesis.text != "One." {
		t.Fatalf("first phrase = %q", firstSynthesis.text)
	}
	if err := firstSynthesis.emit([]byte("a1")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: "One."}, audio{1, "a1"})
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	if err := call.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
	call.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})

	results := []provider.ToolResult{{ID: "call_1", Content: "12:34"}}
	h.client(protocol.ToolResults{Results: results})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "", Source: protocol.Tool})
	if firstSynthesis.ctx.Err() != nil {
		t.Fatal("tool continuation cancelled active synthesis")
	}
	if len(h.connection.out) != 0 {
		t.Fatalf("unexpected frame after tool continuation: %+v", <-h.connection.out)
	}
	secondCall := receive(t, h.responder.calls)
	if !reflect.DeepEqual(secondCall.request.ToolResults, results) {
		t.Fatalf("continuation = %+v", secondCall.request)
	}

	// The queued phrase still plays after the active segment finishes.
	firstSynthesis.finish <- nil
	h.expect(protocol.SegmentEnd{Segment: 1})
	secondSynthesis := receive(t, h.synthesizer)
	if secondSynthesis.text != "Two." {
		t.Fatalf("queued phrase = %q", secondSynthesis.text)
	}
	if err := secondSynthesis.emit([]byte("a2")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 2, Text: "Two."}, audio{2, "a2"})

	secondCall.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.disconnect()
}

func TestToolContinuationQueuesSpokenTailBeforeReply(t *testing.T) {
	h := startToolSteering(t)
	tools := testTools()
	h.client(protocol.ToolsDeclare{Tools: tools})
	h.client(protocol.TextInput{Text: "question"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1}); err != nil {
		t.Fatal(err)
	}
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "Tail"}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Tail"})
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringToolCalls, Request: 1, ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
	firstSynthesis := receive(t, h.synthesizer)
	if firstSynthesis.text != "Tail" {
		t.Fatalf("first spoken phrase = %q, want Tail", firstSynthesis.text)
	}

	// The client answers before the first reply has finished. Its continuation
	// stream must not get ahead of the preceding reply's unspoken tail.
	h.client(protocol.ToolResults{Results: []provider.ToolResult{{ID: "call_1", Content: "12:34"}}})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "", Source: protocol.Tool})
	second := receive(t, h.steering.responses)
	if err := second.emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2}); err != nil {
		t.Fatal(err)
	}
	if err := second.emit(provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 2, Text: "Later. "}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "Later. "})
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})

	if err := firstSynthesis.emit([]byte("a1")); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.SegmentStart{Turn: 1, Segment: 1, Text: "Tail"}, audio{1, "a1"})
	firstSynthesis.finish <- nil
	h.expect(protocol.SegmentEnd{Segment: 1})
	secondSynthesis := receive(t, h.synthesizer)
	if secondSynthesis.text != "Later." {
		t.Fatalf("second spoken phrase = %q, want Later.", secondSynthesis.text)
	}
	second.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.disconnect()
}

func TestDelayedToolResultsDoNotFlushLaterTurn(t *testing.T) {
	h := startTools(t)
	tools := testTools()
	h.client(protocol.ToolsDeclare{Tools: tools})
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.responder.calls)
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	if err := first.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})

	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.responder.calls)
	if err := second.emit(provider.ResponseEvent{Text: "partial"}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 2, Text: "partial"})

	// A delayed result for the first turn arrives while the second turn has an
	// unfinished word. It must not queue or speak that unrelated tail early.
	h.client(protocol.ToolResults{Results: []provider.ToolResult{{ID: "call_1", Content: "now"}}})
	h.expect(protocol.TurnSubmitted{Turn: 3, Text: "", Source: protocol.Tool})
	select {
	case call := <-h.synthesizer:
		t.Fatalf("later turn was flushed early: %q", call.text)
	case <-time.After(50 * time.Millisecond):
	}

	if err := second.emit(provider.ResponseEvent{Text: " end. "}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 2, Text: " end. "})
	synthesis := receive(t, h.synthesizer)
	if synthesis.text != "partial end." {
		t.Fatalf("later turn phrase was cut: %q", synthesis.text)
	}
	second.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2})
	third := receive(t, h.responder.calls)
	wantResults := []provider.ToolResult{{ID: "call_1", Content: "now"}}
	if !reflect.DeepEqual(third.request.ToolResults, wantResults) {
		t.Fatalf("continuation = %+v", third.request)
	}
	third.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 3})
	h.disconnect()
}

func TestMalformedToolResultsAreRecoverable(t *testing.T) {
	h := startTools(t)
	h.client(protocol.ToolsDeclare{Tools: testTools()})
	h.client(protocol.TextInput{Text: "question"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
	first := receive(t, h.responder.calls)
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	if err := first.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})

	malformed := []string{
		`{"type":"tool.results"}`,
		`{"type":"tool.results","data":{"results":null}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1"}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":null}]}}`,
		`{"type":"tool.results","data":{"results":[{"id":"call_1","content":3}]}}`,
	}
	failure := protocol.Failure{Component: protocol.Session, Message: "The tool results did not match the pending tool calls."}
	for _, frame := range malformed {
		message, err := protocol.DecodeClient([]byte(frame))
		if err != nil {
			t.Fatalf("%s: %v", frame, err)
		}
		h.client(message)
		h.expect(failure)
	}

	// The session and pending batch survive, and explicit empty content is valid.
	message, err := protocol.DecodeClient([]byte(`{"type":"tool.results","data":{"results":[{"id":"call_1","content":""}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	h.client(message)
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "", Source: protocol.Tool})
	second := receive(t, h.responder.calls)
	want := provider.Request{
		Tools:       testTools(),
		ToolCalls:   calls,
		ToolResults: []provider.ToolResult{{ID: "call_1", Content: ""}},
	}
	if !reflect.DeepEqual(second.request, want) {
		t.Fatalf("continuation = %+v, want %+v", second.request, want)
	}
	second.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.disconnect()
}

func TestProviderToolCallsAreValidated(t *testing.T) {
	tools := testTools()
	tests := []struct {
		name     string
		declared []provider.ToolDefinition
		calls    []provider.ToolCall
	}{
		{
			name:  "no declaration",
			calls: []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}},
		},
		{
			name:     "undeclared name",
			declared: tools,
			calls:    []provider.ToolCall{{ID: "call_1", Name: "delete_everything", Arguments: "{}"}},
		},
		{
			name:     "empty id",
			declared: tools,
			calls:    []provider.ToolCall{{ID: " \t", Name: "get_current_time", Arguments: "{}"}},
		},
		{
			name:     "duplicate id in batch",
			declared: tools,
			calls: []provider.ToolCall{
				{ID: "call_1", Name: "get_current_time", Arguments: "{}"},
				{ID: "call_1", Name: "get_window_size", Arguments: "{}"},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := startTools(t)
			if test.declared != nil {
				h.client(protocol.ToolsDeclare{Tools: test.declared})
			}
			h.client(protocol.TextInput{Text: "question"})
			h.expect(protocol.TurnSubmitted{Turn: 1, Text: "question", Source: protocol.Typed})
			call := receive(t, h.responder.calls)
			if err := call.emit(provider.ResponseEvent{ToolCalls: test.calls}); err != nil {
				t.Fatal(err)
			}
			h.expect(protocol.Failure{Component: protocol.Responder, Message: replyFailureMessage})
			call.finish <- nil
			h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
			h.client(protocol.ToolResults{Results: []provider.ToolResult{{ID: "call_1", Content: "x"}}})
			h.expect(protocol.Failure{Component: protocol.Session, Message: "The tool results did not match the pending tool calls."})
			h.disconnect()
		})
	}
}

func TestProviderToolCallIDMustBeUnambiguousInSession(t *testing.T) {
	tools := testTools()
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}

	t.Run("pending", func(t *testing.T) {
		h := startTools(t)
		h.client(protocol.ToolsDeclare{Tools: tools})
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.responder.calls)
		if err := first.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
			t.Fatal(err)
		}
		h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
		first.finish <- nil
		h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})

		h.client(protocol.TextInput{Text: "second"})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
		second := receive(t, h.responder.calls)
		if err := second.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
			t.Fatal(err)
		}
		h.expect(protocol.Failure{Component: protocol.Responder, Message: replyFailureMessage})
		second.finish <- nil
		h.expect(protocol.ReplyEnd{Turn: 2}, protocol.ReplySpoken{Turn: 2})

		// The first pending batch is still the only one matching call_1.
		h.client(protocol.ToolResults{Results: []provider.ToolResult{{ID: "call_1", Content: "now"}}})
		h.expect(protocol.TurnSubmitted{Turn: 3, Text: "", Source: protocol.Tool})
		third := receive(t, h.responder.calls)
		if !reflect.DeepEqual(third.request.ToolCalls, calls) {
			t.Fatalf("continuation = %+v", third.request)
		}
		third.finish <- nil
		h.expect(protocol.ReplyEnd{Turn: 3})
		h.disconnect()
	})

	t.Run("answered", func(t *testing.T) {
		h := startTools(t)
		h.client(protocol.ToolsDeclare{Tools: tools})
		h.client(protocol.TextInput{Text: "first"})
		h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
		first := receive(t, h.responder.calls)
		if err := first.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
			t.Fatal(err)
		}
		h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
		first.finish <- nil
		h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
		h.client(protocol.ToolResults{Results: []provider.ToolResult{{ID: "call_1", Content: "now"}}})
		h.expect(protocol.TurnSubmitted{Turn: 2, Text: "", Source: protocol.Tool})
		second := receive(t, h.responder.calls)
		second.finish <- nil
		h.expect(protocol.ReplyEnd{Turn: 2}, protocol.ReplySpoken{Turn: 2})

		h.client(protocol.TextInput{Text: "again"})
		h.expect(protocol.TurnSubmitted{Turn: 3, Text: "again", Source: protocol.Typed})
		third := receive(t, h.responder.calls)
		if err := third.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
			t.Fatal(err)
		}
		h.expect(protocol.Failure{Component: protocol.Responder, Message: replyFailureMessage})
		third.finish <- nil
		h.expect(protocol.ReplyEnd{Turn: 3})
		h.disconnect()
	})
}

func TestToolsWithoutDeclarationStillReachRequestResponder(t *testing.T) {
	h := startTools(t)
	h.client(protocol.TextInput{Text: "hello"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "hello", Source: protocol.Typed})
	call := receive(t, h.responder.calls)
	if call.request.Text != "hello" || len(call.request.Tools) != 0 {
		t.Fatalf("request = %+v", call.request)
	}
	if err := call.emit(provider.ResponseEvent{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "hi"})
	call.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.disconnect()
}

func TestToolResultsInvalidAndStale(t *testing.T) {
	h := startTools(t)
	h.client(protocol.ToolsDeclare{Tools: testTools()})
	h.client(protocol.TextInput{Text: "check"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "check", Source: protocol.Typed})
	first := receive(t, h.responder.calls)
	calls := []provider.ToolCall{
		{ID: "call_1", Name: "get_current_time", Arguments: "{}"},
		{ID: "call_2", Name: "get_window_size", Arguments: "{}"},
	}
	if err := first.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})

	invalid := []protocol.ToolResults{
		{Results: nil},
		{Results: []protocol.ToolResult{{ID: "call_9", Content: "x"}}},
		{Results: []protocol.ToolResult{{ID: "call_1", Content: "x"}, {ID: "call_1", Content: "y"}}},
		{Results: []protocol.ToolResult{{ID: "call_1", Content: "x"}}},
		{Results: []protocol.ToolResult{{ID: "call_1", Content: "x"}, {ID: "call_2", Content: "y"}, {ID: "call_3", Content: "z"}}},
	}
	failure := protocol.Failure{Component: protocol.Session, Message: "The tool results did not match the pending tool calls."}
	for _, message := range invalid {
		h.client(message)
		h.expect(failure)
	}

	// The pending batch is still intact and results are normalized to call order.
	h.client(protocol.ToolResults{Results: []protocol.ToolResult{
		{ID: "call_2", Content: "800x600"},
		{ID: "call_1", Content: "12:34"},
	}})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "", Source: protocol.Tool})
	second := receive(t, h.responder.calls)
	wantResults := []provider.ToolResult{
		{ID: "call_1", Content: "12:34"},
		{ID: "call_2", Content: "800x600"},
	}
	if !reflect.DeepEqual(second.request.ToolCalls, calls) || !reflect.DeepEqual(second.request.ToolResults, wantResults) {
		t.Fatalf("continuation = %+v", second.request)
	}
	second.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.ReplySpoken{Turn: 2})

	// A second batch for the same calls is stale.
	h.client(protocol.ToolResults{Results: []protocol.ToolResult{{ID: "call_1", Content: "again"}}})
	h.expect(failure)
	h.disconnect()
}

func TestToolDeclarationRules(t *testing.T) {
	h := startTools(t)
	h.client(protocol.ToolsDeclare{Tools: []provider.ToolDefinition{{
		Type: "web_search",
		Function: provider.FunctionDefinition{
			Name: "search",
		},
	}}})
	failure := protocol.Failure{Component: protocol.Session, Message: "The tool declaration is invalid."}
	h.expect(failure)

	h.client(protocol.ToolsDeclare{Tools: testTools()})
	h.client(protocol.ToolsDeclare{Tools: testTools()})
	h.expect(protocol.Failure{Component: protocol.Session, Message: "Tools can only be declared once, before input."})

	h.client(protocol.TextInput{Text: "hello"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "hello", Source: protocol.Typed})
	call := receive(t, h.responder.calls)
	call.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	h.client(protocol.ToolsDeclare{Tools: testTools()})
	h.expect(protocol.Failure{Component: protocol.Session, Message: "Tools can only be declared once, before input."})
	h.disconnect()
}

func TestToolResultsWaitInNormalOrdering(t *testing.T) {
	h := startTools(t)
	h.client(protocol.ToolsDeclare{Tools: testTools()})
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.responder.calls)
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	if err := first.emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})

	h.client(protocol.TextInput{Text: "second"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "second", Source: protocol.Typed})
	second := receive(t, h.responder.calls)
	h.client(protocol.ToolResults{Results: []provider.ToolResult{{ID: "call_1", Content: "now"}}})
	h.expect(protocol.TurnSubmitted{Turn: 3, Text: "", Source: protocol.Tool})
	select {
	case call := <-h.responder.calls:
		t.Fatalf("continuation ran early: %+v", call.request)
	case <-time.After(50 * time.Millisecond):
	}
	second.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2}, protocol.ReplySpoken{Turn: 2})
	third := receive(t, h.responder.calls)
	if third.request.ToolResults[0].Content != "now" {
		t.Fatalf("continuation = %+v", third.request)
	}
	third.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 3})
	h.disconnect()
}

type toolSteeringResponseCall struct {
	ctx     context.Context
	request uint32
	turn    provider.Request
	emit    func(provider.SteeringEvent) error
	finish  chan error
}

type fakeToolSteering struct {
	responses chan toolSteeringResponseCall
}

func (f *fakeToolSteering) Respond(context.Context, uint32, string, func(provider.SteeringEvent) error) error {
	return errors.New("legacy steering Respond was used")
}

func (f *fakeToolSteering) RespondRequest(ctx context.Context, request uint32, turn provider.Request, emit func(provider.SteeringEvent) error) error {
	call := toolSteeringResponseCall{ctx, request, turn, emit, make(chan error)}
	f.responses <- call
	select {
	case err := <-call.finish:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type fakeToolSteeringResponder struct {
	steering *fakeToolSteering
}

func (f *fakeToolSteeringResponder) Respond(context.Context, string, func(string) error) error {
	return errors.New("serial Respond was used")
}

func (f *fakeToolSteeringResponder) OpenSteering() provider.Steering { return f.steering }

type toolSteeringHarness struct {
	t           *testing.T
	connection  *fakeConnection
	recognizer  *fakeRecognizer
	synthesizer fakeSynthesizer
	steering    *fakeToolSteering
	done        chan error
}

func startToolSteering(t *testing.T) *toolSteeringHarness {
	t.Helper()
	steering := &fakeToolSteering{responses: make(chan toolSteeringResponseCall, 10)}
	h := &toolSteeringHarness{
		t:           t,
		connection:  &fakeConnection{make(chan protocol.ClientMessage), make(chan any, 100)},
		recognizer:  &fakeRecognizer{make(chan provider.Transcript), make(chan error, 1), make(chan struct{})},
		synthesizer: make(fakeSynthesizer, 10),
		steering:    steering,
		done:        make(chan error, 1),
	}
	run := newSessionFunc(h.recognizer, h.synthesizer, &fakeToolSteeringResponder{steering}, patient)
	go func() { h.done <- run(context.Background(), h.connection) }()
	h.expect(protocol.Ready{})
	return h
}

func (h *toolSteeringHarness) expect(wanted ...any) {
	h.t.Helper()
	for _, want := range wanted {
		if got := receive(h.t, h.connection.out); !reflect.DeepEqual(got, want) {
			h.t.Fatalf("got %T %+v, want %T %+v", got, got, want, want)
		}
	}
}

func (h *toolSteeringHarness) client(message protocol.ClientMessage) {
	h.connection.in <- message
}

func (h *toolSteeringHarness) disconnect() {
	h.t.Helper()
	close(h.connection.in)
	if err := receive(h.t, h.done); !errors.Is(err, errDisconnected) {
		h.t.Fatalf("session returned %v", err)
	}
}

func TestSteeringToolsForwardedAndContinued(t *testing.T) {
	h := startToolSteering(t)
	tools := testTools()
	h.client(protocol.ToolsDeclare{Tools: tools})
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	if !reflect.DeepEqual(first.turn.Tools, tools) || first.turn.Text != "first" {
		t.Fatalf("first turn = %+v", first.turn)
	}
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1}); err != nil {
		t.Fatal(err)
	}
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringDelta, Request: 1, Text: "Working. "}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyDelta{Turn: 1, Text: "Working. "})
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringToolCalls, Request: 1, ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 1, Calls: calls})
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})

	results := []provider.ToolResult{{ID: "call_1", Content: "12:34"}}
	h.client(protocol.ToolResults{Results: results})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "", Source: protocol.Tool})
	second := receive(t, h.steering.responses)
	want := provider.Request{Tools: tools, ToolCalls: calls, ToolResults: results}
	if !reflect.DeepEqual(second.turn, want) {
		t.Fatalf("continuation turn = %+v, want %+v", second.turn, want)
	}
	if err := second.emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2}); err != nil {
		t.Fatal(err)
	}
	second.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.disconnect()
}

func TestSteeringRejectsUndeclaredProviderToolCalls(t *testing.T) {
	h := startToolSteering(t)
	h.client(protocol.ToolsDeclare{Tools: testTools()})
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	call := receive(t, h.steering.responses)
	if err := call.emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1}); err != nil {
		t.Fatal(err)
	}
	calls := []provider.ToolCall{{ID: "call_1", Name: "delete_everything", Arguments: "{}"}}
	if err := call.emit(provider.SteeringEvent{Kind: provider.SteeringToolCalls, Request: 1, ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.Failure{Component: protocol.Responder, Message: replyFailureMessage})
	call.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 1})
	h.disconnect()
}

func TestSteeringToolCallsRouteToTargetTurn(t *testing.T) {
	h := startToolSteering(t)
	h.client(protocol.ToolsDeclare{Tools: testTools()})
	h.client(protocol.TextInput{Text: "first"})
	h.expect(protocol.TurnSubmitted{Turn: 1, Text: "first", Source: protocol.Typed})
	first := receive(t, h.steering.responses)
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 1}); err != nil {
		t.Fatal(err)
	}
	h.client(protocol.TextInput{Text: "correct"})
	h.expect(protocol.TurnSubmitted{Turn: 2, Text: "correct", Source: protocol.Typed})
	second := receive(t, h.steering.responses)
	if err := second.emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: 2}); err != nil {
		t.Fatal(err)
	}
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringApplied, Request: 1, Target: 2}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ReplyEnd{Turn: 1}, protocol.ReplySpoken{Turn: 1})
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	if err := first.emit(provider.SteeringEvent{Kind: provider.SteeringToolCalls, Request: 2, ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	h.expect(protocol.ToolCalls{Turn: 2, Calls: calls})
	if err := second.emit(provider.SteeringEvent{Kind: provider.SteeringSteered, Request: 2, Target: 1}); err != nil {
		t.Fatal(err)
	}
	second.finish <- nil
	first.finish <- nil
	h.expect(protocol.ReplyEnd{Turn: 2})
	h.disconnect()
}
