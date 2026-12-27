package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/config"
	"colloquy/internal/provider"
)

type assistantRequest struct {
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
	Tools []provider.ToolDefinition `json:"tools"`
}

func TestToolExchangeEndToEnd(t *testing.T) {
	requests := make(chan assistantRequest, 4)
	var nextID atomic.Uint32
	assistant := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		var decoded assistantRequest
		if err := json.Unmarshal(body, &decoded); err != nil {
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		requests <- decoded
		id := fmt.Sprintf("chatcmpl-%d", nextID.Add(1))
		writer.Header().Set("Content-Type", "text/event-stream")
		if len(decoded.Messages) > 0 && decoded.Messages[0].Role == "user" {
			io.WriteString(writer,
				"data: {\"id\":\""+id+"\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n"+
					"data: {\"id\":\""+id+"\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_current_time\",\"arguments\":\"{}\"}}]}}]}\n\n"+
					"data: {\"id\":\""+id+"\",\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			writer.(http.Flusher).Flush()
			return
		}
		io.WriteString(writer,
			"data: {\"id\":\""+id+"\",\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"It is 12:34. \"}}]}\n\n"+
				"data: {\"id\":\""+id+"\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		writer.(http.Flusher).Flush()
	}))
	t.Cleanup(assistant.Close)

	_, origin := startApplicationWith(t, func(string) (config.Config, error) {
		return config.Config{
			SonioxAPIKey:    "key",
			SonioxVoice:     "voice",
			StavrobotURL:    assistant.URL + "/v1",
			StavrobotAPIKey: "key",
		}, nil
	})
	b := connect(t, origin)

	tools := []provider.ToolDefinition{{
		Type: "function",
		Function: provider.FunctionDefinition{
			Name:        "get_current_time",
			Description: "Get the current time.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
		},
	}}
	declare, err := json.Marshal(map[string]any{
		"type": "tools.declare",
		"data": map[string]any{"tools": tools},
	})
	if err != nil {
		t.Fatal(err)
	}
	b.send(string(declare))
	b.typeText("time")
	if got := b.await("turn.submitted").Data; got.Turn != 1 || got.Text != "time" || got.Source != "typed" {
		t.Fatalf("turn.submitted = %+v", got)
	}
	callsFrame := b.await("tool.calls")
	if callsFrame.Data.Turn != 1 || len(callsFrame.Data.Calls) != 1 {
		t.Fatalf("tool.calls = %+v", callsFrame.Data)
	}
	call := callsFrame.Data.Calls[0]
	if call.ID != "call_1" || call.Name != "get_current_time" || call.Arguments != "{}" {
		t.Fatalf("tool call = %+v", call)
	}
	if got := b.await("reply.end").Data; got.Turn != 1 {
		t.Fatalf("reply.end = %+v", got)
	}
	first := receiveAssistant(t, requests)
	if !reflect.DeepEqual(first.Tools, tools) || len(first.Messages) != 1 || first.Messages[0].Role != "user" || first.Messages[0].Content == nil || *first.Messages[0].Content != "time" {
		t.Fatalf("first assistant request = %+v", first)
	}

	results, err := json.Marshal(map[string]any{
		"type": "tool.results",
		"data": map[string]any{
			"results": []map[string]any{{"id": "call_1", "content": "12:34"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	b.send(string(results))
	if got := b.await("turn.submitted").Data; got.Turn != 2 || got.Source != "tool" || got.Text != "" {
		t.Fatalf("tool turn.submitted = %+v", got)
	}
	if got := b.await("reply.delta").Data; got.Turn != 2 || got.Text != "It is 12:34. " {
		t.Fatalf("reply.delta = %+v", got)
	}
	if got := b.await("reply.end").Data; got.Turn != 2 {
		t.Fatalf("reply.end = %+v", got)
	}
	second := receiveAssistant(t, requests)
	if !reflect.DeepEqual(second.Tools, tools) || len(second.Messages) != 2 {
		t.Fatalf("second assistant request = %+v", second)
	}
	if second.Messages[0].Role != "assistant" || len(second.Messages[0].ToolCalls) != 1 || second.Messages[0].ToolCalls[0].ID != "call_1" {
		t.Fatalf("assistant message = %+v", second.Messages[0])
	}
	if second.Messages[1].Role != "tool" || second.Messages[1].ToolCallID != "call_1" || second.Messages[1].Content == nil || *second.Messages[1].Content != "12:34" {
		t.Fatalf("tool message = %+v", second.Messages[1])
	}

	b.send(string(results))
	if got := b.await("error").Data; got.Component != "session" {
		t.Fatalf("stale result error = %+v", got)
	}
	if err := b.socket.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
}

func receiveAssistant(t *testing.T, requests <-chan assistantRequest) assistantRequest {
	t.Helper()
	select {
	case request := <-requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for assistant request")
		return assistantRequest{}
	}
}
