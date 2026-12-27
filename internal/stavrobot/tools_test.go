package stavrobot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"colloquy/internal/provider"
)

type recordedRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role       string  `json:"role"`
		Content    *string `json:"content"`
		ToolCallID string  `json:"tool_call_id"`
		ToolCalls  []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"messages"`
	Tools  []provider.ToolDefinition `json:"tools"`
	Stream bool                      `json:"stream"`
}

func testTools() []provider.ToolDefinition {
	return []provider.ToolDefinition{{
		Type: "function",
		Function: provider.FunctionDefinition{
			Name:        "get_current_time",
			Description: "Get the current time.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		},
	}}
}

func TestToolsStreamedAndForwarded(t *testing.T) {
	tools := testTools()
	var got recordedRequest
	client := newClient(t, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		stream(writer,
			`data: {"choices":[{"delta":{"role":"assistant","content":"Checking. "}}]}`+"\n\n",
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_current_time","arguments":"{"}}]}}]}`+"\n\n",
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}},{"index":1,"id":"call_2","type":"function","function":{"name":"get_window_size","arguments":"{}"}}]}}]}`+"\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n",
		)
	})
	var events []provider.ResponseEvent
	err := client.RespondRequest(context.Background(), provider.Request{Text: "what time", Tools: tools}, func(event provider.ResponseEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 1 || got.Messages[0].Role != "user" || got.Messages[0].Content == nil || *got.Messages[0].Content != "what time" {
		t.Fatalf("messages = %+v", got.Messages)
	}
	if !reflect.DeepEqual(got.Tools, tools) {
		t.Fatalf("tools = %+v", got.Tools)
	}
	wantEvents := []provider.ResponseEvent{
		{Text: "Checking. "},
		{ToolCalls: []provider.ToolCall{
			{ID: "call_1", Name: "get_current_time", Arguments: "{}"},
			{ID: "call_2", Name: "get_window_size", Arguments: "{}"},
		}},
	}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("events = %+v, want %+v", events, wantEvents)
	}
}

func TestToolContinuationRequest(t *testing.T) {
	tools := testTools()
	var got recordedRequest
	client := newClient(t, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		stream(writer,
			`data: {"choices":[{"delta":{"content":"It is 12:34."}}]}`+"\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n",
		)
	})
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	results := []provider.ToolResult{{ID: "call_1", Content: "12:34"}}
	var text strings.Builder
	err := client.RespondRequest(context.Background(), provider.Request{Tools: tools, ToolCalls: calls, ToolResults: results}, func(event provider.ResponseEvent) error {
		text.WriteString(event.Text)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "It is 12:34." {
		t.Fatalf("reply = %q", text.String())
	}
	if !reflect.DeepEqual(got.Tools, tools) {
		t.Fatalf("tools = %+v", got.Tools)
	}
	if len(got.Messages) != 2 {
		t.Fatalf("messages = %+v", got.Messages)
	}
	assistant, result := got.Messages[0], got.Messages[1]
	if assistant.Role != "assistant" || assistant.Content != nil || len(assistant.ToolCalls) != 1 {
		t.Fatalf("assistant message = %+v", assistant)
	}
	call := assistant.ToolCalls[0]
	if call.ID != "call_1" || call.Type != "function" || call.Function.Name != "get_current_time" || call.Function.Arguments != "{}" {
		t.Fatalf("assistant tool call = %+v", call)
	}
	if result.Role != "tool" || result.ToolCallID != "call_1" || result.Content == nil || *result.Content != "12:34" {
		t.Fatalf("tool message = %+v", result)
	}
}

func TestSteeringToolsForwardedAndContinued(t *testing.T) {
	tools := testTools()
	bodies := make(chan recordedRequest, 2)
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		var decoded recordedRequest
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Errorf("decode request: %v", err)
		}
		bodies <- decoded
		if len(decoded.Messages) > 0 && decoded.Messages[0].Role == "assistant" {
			stream(writer,
				`data: {"id":"chatcmpl-B","choices":[{"delta":{"role":"assistant","content":"It is 12:34."}}]}`+"\n\n",
				`data: {"id":"chatcmpl-B","choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n",
			)
			return
		}
		stream(writer,
			`data: {"id":"chatcmpl-A","choices":[{"delta":{"role":"assistant"}}]}`+"\n\n",
			`data: {"id":"chatcmpl-A","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_current_time","arguments":"{}"}}]}}]}`+"\n\n",
			`data: {"id":"chatcmpl-A","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n",
		)
	})
	steering, ok := client.OpenSteering().(provider.RequestSteering)
	if !ok {
		t.Fatal("steering does not accept tool requests")
	}
	var firstEvents []provider.SteeringEvent
	if err := steering.RespondRequest(context.Background(), 1, provider.Request{Text: "time", Tools: tools}, func(event provider.SteeringEvent) error {
		firstEvents = append(firstEvents, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	calls := []provider.ToolCall{{ID: "call_1", Name: "get_current_time", Arguments: "{}"}}
	wantFirst := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 1},
		{Kind: provider.SteeringToolCalls, Request: 1, ToolCalls: calls},
	}
	if !reflect.DeepEqual(firstEvents, wantFirst) {
		t.Fatalf("first events = %+v, want %+v", firstEvents, wantFirst)
	}
	firstBody := <-bodies
	if !reflect.DeepEqual(firstBody.Tools, tools) {
		t.Fatalf("first tools = %+v", firstBody.Tools)
	}

	var secondEvents []provider.SteeringEvent
	results := []provider.ToolResult{{ID: "call_1", Content: "12:34"}}
	if err := steering.RespondRequest(context.Background(), 2, provider.Request{
		Tools:       tools,
		ToolCalls:   calls,
		ToolResults: results,
	}, func(event provider.SteeringEvent) error {
		secondEvents = append(secondEvents, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantSecond := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 2},
		{Kind: provider.SteeringDelta, Request: 2, Text: "It is 12:34."},
	}
	if !reflect.DeepEqual(secondEvents, wantSecond) {
		t.Fatalf("second events = %+v, want %+v", secondEvents, wantSecond)
	}
	secondBody := <-bodies
	if !reflect.DeepEqual(secondBody.Tools, tools) || len(secondBody.Messages) != 2 || secondBody.Messages[0].Role != "assistant" || secondBody.Messages[1].Role != "tool" {
		t.Fatalf("second request = %+v", secondBody)
	}
}

func TestSteeringClearsPartialToolCallsOnDestinationChange(t *testing.T) {
	started := make(chan struct{})
	allowMarker := make(chan struct{})
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		switch body.Messages[0].Content {
		case "first":
			stream(writer,
				`data: {"id":"chatcmpl-A","choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_old","type":"function","function":{"name":"get_current_time","arguments":"{"}}]}}]}`+"\n\n",
			)
			close(started)
			select {
			case <-allowMarker:
			case <-request.Context().Done():
				return
			}
			stream(writer,
				`data: {"id":"chatcmpl-A","choices":[{"delta":{}}],"stavrobot":{"event":"steering_applied","request":"chatcmpl-B"}}`+"\n\n",
				`data: {"id":"chatcmpl-A","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_new","type":"function","function":{"name":"get_window_size","arguments":"{}"}}]}}]}`+"\n\n",
				`data: {"id":"chatcmpl-A","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n",
			)
		case "second":
			stream(writer,
				`data: {"id":"chatcmpl-B","choices":[{"delta":{"role":"assistant"}}]}`+"\n\n",
				`data: {"id":"chatcmpl-B","choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n",
			)
		}
	})
	steering, ok := client.OpenSteering().(provider.RequestSteering)
	if !ok {
		t.Fatal("steering does not accept tool requests")
	}
	first, second := &eventRecorder{}, &eventRecorder{}
	done := make(chan error, 2)
	go func() {
		done <- steering.RespondRequest(context.Background(), 1, provider.Request{Text: "first"}, first.emit)
	}()
	<-started
	waitFor(t, func() bool { return len(first.snapshot()) >= 1 })
	go func() {
		done <- steering.RespondRequest(context.Background(), 2, provider.Request{Text: "second"}, second.emit)
	}()
	waitFor(t, func() bool { return len(second.snapshot()) >= 1 })
	close(allowMarker)
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("responder did not finish")
		}
	}

	wantFirst := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 1},
		{Kind: provider.SteeringApplied, Request: 1, Target: 2},
		{Kind: provider.SteeringToolCalls, Request: 2, ToolCalls: []provider.ToolCall{
			{ID: "call_new", Name: "get_window_size", Arguments: "{}"},
		}},
	}
	got := first.snapshot()
	if !reflect.DeepEqual(got, wantFirst) {
		t.Fatalf("first events = %+v, want %+v", got, wantFirst)
	}
}

func TestToolCallStreamErrors(t *testing.T) {
	tests := map[string]string{
		"missing id":   `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"x","arguments":"{}"}}]}}]}` + "\n\n",
		"no calls":     `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"duplicate id": `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"x","arguments":"{}"}},{"index":1,"id":"a","function":{"name":"y","arguments":"{}"}}]}}]}` + "\n\n",
	}
	for name, chunks := range tests {
		t.Run(name, func(t *testing.T) {
			client := newClient(t, func(writer http.ResponseWriter, request *http.Request) {
				stream(writer, chunks, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			})
			err := client.RespondRequest(context.Background(), provider.Request{Text: "hi"}, func(provider.ResponseEvent) error { return nil })
			if err == nil {
				t.Fatal("malformed tool calls were accepted")
			}
		})
	}
}
