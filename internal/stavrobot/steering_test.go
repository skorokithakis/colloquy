package stavrobot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"colloquy/internal/provider"
)

func newSteeringClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(server.URL+"/v1/", "test-key", "test-model")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type eventRecorder struct {
	mu     sync.Mutex
	events []provider.SteeringEvent
}

func (r *eventRecorder) emit(event provider.SteeringEvent) error {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
	return nil
}

func (r *eventRecorder) snapshot() []provider.SteeringEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]provider.SteeringEvent(nil), r.events...)
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSteeringMarkerBeforeCorrectionID(t *testing.T) {
	sendMarker := make(chan struct{})
	markerWritten := make(chan struct{})
	allowCorrection := make(chan struct{})
	var mu sync.Mutex
	var requests []*http.Request
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, request.Clone(context.Background()))
		mu.Unlock()
		switch body.Messages[0].Content {
		case "first":
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
			select {
			case <-sendMarker:
			case <-request.Context().Done():
				return
			}
			stream(writer,
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":null}],\"stavrobot\":{\"event\":\"steering_applied\",\"request\":\"chatcmpl-B\"}}\n\n",
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"Updated \"}}]}\n\n",
			)
			close(markerWritten)
			select {
			case <-allowCorrection:
			case <-request.Context().Done():
				return
			}
			stream(writer,
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"answer. \"}}]}\n\n",
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			)
		case "second":
			select {
			case <-markerWritten:
			case <-request.Context().Done():
				return
			}
			stream(writer, "data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
			close(allowCorrection)
			stream(writer, "data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"stavrobot\":{\"event\":\"steered\",\"into\":\"chatcmpl-A\"}}\n\ndata: [DONE]\n\n")
		}
	})
	steering := client.OpenSteering()
	if steering == nil {
		t.Fatal("steering was not opened")
	}
	first, second := &eventRecorder{}, &eventRecorder{}
	done := make(chan error, 2)
	go func() {
		done <- steering.Respond(context.Background(), 1, "first", first.emit)
	}()
	waitFor(t, func() bool { return len(first.snapshot()) >= 1 })
	go func() {
		done <- steering.Respond(context.Background(), 2, "second", second.emit)
	}()
	close(sendMarker)
	select {
	case <-markerWritten:
	case <-time.After(5 * time.Second):
		t.Fatal("marker was not written")
	}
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

	firstEvents := first.snapshot()
	wantFirst := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 1},
		{Kind: provider.SteeringApplied, Request: 1, Target: 2},
		{Kind: provider.SteeringDelta, Request: 2, Text: "Updated "},
		{Kind: provider.SteeringDelta, Request: 2, Text: "answer. "},
	}
	if len(firstEvents) != len(wantFirst) {
		t.Fatalf("first events = %+v", firstEvents)
	}
	for index, want := range wantFirst {
		if !reflect.DeepEqual(firstEvents[index], want) {
			t.Fatalf("first event %d = %+v, want %+v", index, firstEvents[index], want)
		}
	}
	secondEvents := second.snapshot()
	wantSecond := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 2},
		{Kind: provider.SteeringSteered, Request: 2, Target: 1},
	}
	if len(secondEvents) != len(wantSecond) {
		t.Fatalf("second events = %+v", secondEvents)
	}
	for index, want := range wantSecond {
		if !reflect.DeepEqual(secondEvents[index], want) {
			t.Fatalf("second event %d = %+v, want %+v", index, secondEvents[index], want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("sent %d requests", len(requests))
	}
	for _, request := range requests {
		if request.Header.Get("X-Stavrobot-Steer") != "true" {
			t.Errorf("steer header = %q", request.Header.Get("X-Stavrobot-Steer"))
		}
	}
}

func TestSteeringMarkerAfterCorrectionDied(t *testing.T) {
	allowMarker := make(chan struct{})
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Messages []struct{ Content string }
		}
		json.NewDecoder(request.Body).Decode(&body)
		switch body.Messages[0].Content {
		case "first":
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
			select {
			case <-allowMarker:
			case <-request.Context().Done():
				return
			}
			stream(writer,
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":null}],\"stavrobot\":{\"event\":\"steering_applied\",\"request\":\"chatcmpl-B\"}}\n\n",
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"Answer on A. \"}}]}\n\n",
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			)
		case "second":
			stream(writer, "data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
		}
	})
	steering := client.OpenSteering()
	first, second := &eventRecorder{}, &eventRecorder{}
	done := make(chan error, 2)
	go func() { done <- steering.Respond(context.Background(), 1, "first", first.emit) }()
	waitFor(t, func() bool { return len(first.snapshot()) >= 1 })
	go func() { done <- steering.Respond(context.Background(), 2, "second", second.emit) }()
	if err := <-done; err == nil {
		t.Fatal("dead correction stream returned no error")
	}
	close(allowMarker)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	want := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 1},
		{Kind: provider.SteeringApplied, Request: 1, Target: 2},
		{Kind: provider.SteeringDelta, Request: 2, Text: "Answer on A. "},
	}
	events := first.snapshot()
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	for index, expected := range want {
		if !reflect.DeepEqual(events[index], expected) {
			t.Fatalf("event %d = %+v, want %+v", index, events[index], expected)
		}
	}
}

func TestSteeringLateCorrectionGetsOwnReply(t *testing.T) {
	finishFirst := make(chan struct{})
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Messages []struct{ Content string }
		}
		json.NewDecoder(request.Body).Decode(&body)
		switch body.Messages[0].Content {
		case "first":
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"Early A. \"}}]}\n\n")
			select {
			case <-finishFirst:
			case <-request.Context().Done():
				return
			}
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"Late A. \"}}]}\n\ndata: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		case "second":
			stream(writer,
				"data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
				"data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{\"content\":\"Reply B. \"}}]}\n\n",
				"data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			)
		}
	})
	steering := client.OpenSteering()
	first, second := &eventRecorder{}, &eventRecorder{}
	done := make(chan error, 2)
	go func() { done <- steering.Respond(context.Background(), 1, "first", first.emit) }()
	waitFor(t, func() bool { return len(first.snapshot()) >= 2 })
	go func() { done <- steering.Respond(context.Background(), 2, "second", second.emit) }()
	waitFor(t, func() bool { return len(second.snapshot()) >= 2 })
	close(finishFirst)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	wantFirst := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 1},
		{Kind: provider.SteeringDelta, Request: 1, Text: "Early A. "},
		{Kind: provider.SteeringDelta, Request: 1, Text: "Late A. "},
	}
	got := first.snapshot()
	if len(got) != len(wantFirst) {
		t.Fatalf("first events = %+v", got)
	}
	for index, want := range wantFirst {
		if !reflect.DeepEqual(got[index], want) {
			t.Fatalf("first event %d = %+v, want %+v", index, got[index], want)
		}
	}
	wantSecond := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 2},
		{Kind: provider.SteeringDelta, Request: 2, Text: "Reply B. "},
	}
	got = second.snapshot()
	if len(got) != len(wantSecond) {
		t.Fatalf("second events = %+v", got)
	}
	for index, want := range wantSecond {
		if !reflect.DeepEqual(got[index], want) {
			t.Fatalf("second event %d = %+v, want %+v", index, got[index], want)
		}
	}
}

func TestSteeringRejectsMissingIDAndUnknownTarget(t *testing.T) {
	t.Run("missing id", func(t *testing.T) {
		client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
			stream(writer,
				"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			)
		})
		err := client.OpenSteering().Respond(context.Background(), 1, "hi", func(provider.SteeringEvent) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "completion id") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("unknown target", func(t *testing.T) {
		client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
			stream(writer,
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
				"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":null}],\"stavrobot\":{\"event\":\"steering_applied\",\"request\":\"chatcmpl-Z\"}}\n\n",
			)
		})
		var events []provider.SteeringEvent
		err := client.OpenSteering().Respond(context.Background(), 1, "hi", func(event provider.SteeringEvent) error {
			events = append(events, event)
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "unknown") || len(events) != 1 {
			t.Fatalf("error = %v, events = %+v", err, events)
		}
	})
}
