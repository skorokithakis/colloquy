package demo

import (
	"context"
	"strings"
	"testing"

	"colloquy/internal/provider"
)

func TestDemoToolCommandAndEcho(t *testing.T) {
	responder := &Responder{interval: 0}
	tools := []provider.ToolDefinition{{
		Type: "function",
		Function: provider.FunctionDefinition{
			Name: "get_current_time",
		},
	}}
	var events []provider.ResponseEvent
	if err := responder.RespondRequest(context.Background(), provider.Request{Text: "tool get_current_time", Tools: tools}, func(event provider.ResponseEvent) error {
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Text != "" || len(events[0].ToolCalls) != 1 {
		t.Fatalf("events = %+v", events)
	}
	call := events[0].ToolCalls[0]
	if call.ID == "" || call.Name != "get_current_time" || call.Arguments != "{}" {
		t.Fatalf("tool call = %+v", call)
	}

	var reply strings.Builder
	results := []provider.ToolResult{{ID: events[0].ToolCalls[0].ID, Content: "12:34"}}
	if err := responder.RespondRequest(context.Background(), provider.Request{Tools: tools, ToolCalls: events[0].ToolCalls, ToolResults: results}, func(event provider.ResponseEvent) error {
		reply.WriteString(event.Text)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if reply.String() != "12:34" {
		t.Fatalf("reply = %q", reply.String())
	}
}

func TestDemoUndeclaredToolIsNotCalled(t *testing.T) {
	responder := &Responder{interval: 0}
	tools := []provider.ToolDefinition{{
		Type: "function",
		Function: provider.FunctionDefinition{
			Name: "get_current_time",
		},
	}}
	for _, message := range []string{"tool get_window_size", "get_current_time"} {
		var reply strings.Builder
		err := responder.RespondRequest(context.Background(), provider.Request{Text: message, Tools: tools}, func(event provider.ResponseEvent) error {
			if len(event.ToolCalls) > 0 {
				t.Fatalf("%q invoked a tool: %+v", message, event.ToolCalls)
			}
			reply.WriteString(event.Text)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if reply.String() != "You said: "+message {
			t.Fatalf("%q reply = %q", message, reply.String())
		}
	}
}
