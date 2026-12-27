package stavrobot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"colloquy/internal/provider"
)

func newSteeringClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(server.URL+"/v1/", "test-key", "test-model", true)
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
			writer.Header().Set("X-Stavrobot-Stop", "true")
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
			writer.Header().Set("X-Stavrobot-Stop", "true")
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
		{Kind: provider.SteeringStarted, Request: 1, Stoppable: true},
		{Kind: provider.SteeringApplied, Request: 1, Target: 2},
		{Kind: provider.SteeringDelta, Request: 2, Text: "Updated "},
		{Kind: provider.SteeringDelta, Request: 2, Text: "answer. "},
	}
	if len(firstEvents) != len(wantFirst) {
		t.Fatalf("first events = %+v", firstEvents)
	}
	for index, want := range wantFirst {
		if firstEvents[index] != want {
			t.Fatalf("first event %d = %+v, want %+v", index, firstEvents[index], want)
		}
	}
	secondEvents := second.snapshot()
	wantSecond := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 2, Stoppable: true},
		{Kind: provider.SteeringSteered, Request: 2, Target: 1},
	}
	if len(secondEvents) != len(wantSecond) {
		t.Fatalf("second events = %+v", secondEvents)
	}
	for index, want := range wantSecond {
		if secondEvents[index] != want {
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
		{Kind: provider.SteeringStarted, Request: 1, Stoppable: false},
		{Kind: provider.SteeringApplied, Request: 1, Target: 2},
		{Kind: provider.SteeringDelta, Request: 2, Text: "Answer on A. "},
	}
	events := first.snapshot()
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	for index, expected := range want {
		if events[index] != expected {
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
			writer.Header().Set("X-Stavrobot-Stop", "true")
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"Early A. \"}}]}\n\n")
			select {
			case <-finishFirst:
			case <-request.Context().Done():
				return
			}
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"Late A. \"}}]}\n\ndata: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		case "second":
			writer.Header().Set("X-Stavrobot-Stop", "true")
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
		{Kind: provider.SteeringStarted, Request: 1, Stoppable: true},
		{Kind: provider.SteeringDelta, Request: 1, Text: "Early A. "},
		{Kind: provider.SteeringDelta, Request: 1, Text: "Late A. "},
	}
	got := first.snapshot()
	if len(got) != len(wantFirst) {
		t.Fatalf("first events = %+v", got)
	}
	for index, want := range wantFirst {
		if got[index] != want {
			t.Fatalf("first event %d = %+v, want %+v", index, got[index], want)
		}
	}
	wantSecond := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 2, Stoppable: true},
		{Kind: provider.SteeringDelta, Request: 2, Text: "Reply B. "},
	}
	got = second.snapshot()
	if len(got) != len(wantSecond) {
		t.Fatalf("second events = %+v", got)
	}
	for index, want := range wantSecond {
		if got[index] != want {
			t.Fatalf("second event %d = %+v, want %+v", index, got[index], want)
		}
	}
}

func TestSteeringStopControl(t *testing.T) {
	abortOriginal := make(chan struct{})
	dropCorrection := make(chan struct{})
	var mu sync.Mutex
	var controlBody string
	var controlHeaders http.Header
	var requests atomic.Int32
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		content := body.Messages[0].Content
		if content == "/stop" {
			encoded, _ := json.Marshal(body)
			mu.Lock()
			controlBody = string(encoded)
			controlHeaders = request.Header.Clone()
			mu.Unlock()
			writer.Header().Set("Content-Type", "text/event-stream")
			stream(writer,
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}],\"stavrobot\":{\"event\":\"stopped\"}}\n\n",
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			)
			return
		}
		writer.Header().Set("X-Stavrobot-Stop", "true")
		if content == "correction" {
			stream(writer, "data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
			select {
			case <-dropCorrection:
			case <-request.Context().Done():
				return
			}
			stream(writer,
				"data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{\"content\":\"ack\"}}],\"stavrobot\":{\"event\":\"stopped\"}}\n\n",
				"data: {\"id\":\"chatcmpl-B\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			)
			return
		}
		stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
		select {
		case <-abortOriginal:
		case <-request.Context().Done():
			return
		}
		stream(writer,
			"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"stale\"}}],\"stavrobot\":{\"event\":\"stopped\"}}\n\n",
			"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		)
	})
	steering := client.OpenSteering()
	original := &eventRecorder{}
	correction := &eventRecorder{}
	done := make(chan error, 2)
	go func() { done <- steering.Respond(context.Background(), 1, "work", original.emit) }()
	waitFor(t, func() bool { return len(original.snapshot()) >= 1 })
	go func() { done <- steering.Respond(context.Background(), 2, "correction", correction.emit) }()
	waitFor(t, func() bool { return len(correction.snapshot()) >= 1 })
	stopped := make(chan struct{})
	var result provider.StopResult
	var stopErr error
	go func() {
		result, stopErr = steering.Stop(context.Background(), 1)
		close(stopped)
	}()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return controlHeaders != nil
	})
	close(abortOriginal)
	close(dropCorrection)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	<-stopped
	if stopErr != nil || result != provider.StopStopped {
		t.Fatalf("stop = %v, %v", result, stopErr)
	}
	wantEvents := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 1, Stoppable: true},
		{Kind: provider.SteeringStopped, Request: 1},
	}
	events := original.snapshot()
	if len(events) != len(wantEvents) || events[0] != wantEvents[0] || events[1] != wantEvents[1] {
		t.Fatalf("events after stop = %+v", events)
	}
	wantCorrection := []provider.SteeringEvent{
		{Kind: provider.SteeringStarted, Request: 2, Stoppable: true},
		{Kind: provider.SteeringStopped, Request: 2},
	}
	correctionEvents := correction.snapshot()
	if len(correctionEvents) != len(wantCorrection) || correctionEvents[0] != wantCorrection[0] || correctionEvents[1] != wantCorrection[1] {
		t.Fatalf("correction events after stop = %+v", correctionEvents)
	}
	mu.Lock()
	defer mu.Unlock()
	if controlHeaders.Get("X-Stavrobot-Steer") != "true" || controlHeaders.Get("X-Stavrobot-Stop") != "chatcmpl-A" {
		t.Fatalf("control headers = %v", controlHeaders)
	}
	if !strings.Contains(controlBody, `"content":"/stop"`) || !strings.Contains(controlBody, `"model":"test-model"`) {
		t.Fatalf("control body = %s", controlBody)
	}
	if requests.Load() != 3 {
		t.Fatalf("sent %d requests", requests.Load())
	}
}

func TestSteeringStopDoesNotSendWhenUnsupportedOrStale(t *testing.T) {
	finish := make(chan struct{})
	var requests atomic.Int32
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		io.Copy(io.Discard, request.Body)
		stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
		select {
		case <-finish:
		case <-request.Context().Done():
			return
		}
		stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})
	steering := client.OpenSteering()
	recorder := &eventRecorder{}
	done := make(chan error, 1)
	go func() { done <- steering.Respond(context.Background(), 1, "work", recorder.emit) }()
	waitFor(t, func() bool { return len(recorder.snapshot()) >= 1 })
	if _, err := steering.Stop(context.Background(), 1); !errors.Is(err, provider.ErrStopUnsupported) {
		t.Fatalf("unsupported stop = %v", err)
	}
	if _, err := steering.Stop(context.Background(), 9); !errors.Is(err, provider.ErrStopStale) {
		t.Fatalf("unknown stop = %v", err)
	}
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := steering.Stop(context.Background(), 1); !errors.Is(err, provider.ErrStopStale) {
		t.Fatalf("stale stop = %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("sent %d requests; a stop control request must not be sent", requests.Load())
	}
}

func TestSteeringStopIgnoredAndFailures(t *testing.T) {
	t.Run("ignored", func(t *testing.T) {
		finish := make(chan struct{})
		client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
			var body struct {
				Messages []struct{ Content string }
			}
			json.NewDecoder(request.Body).Decode(&body)
			writer.Header().Set("Content-Type", "text/event-stream")
			if body.Messages[0].Content == "/stop" {
				stream(writer,
					"data: {\"stavrobot\":{\"event\":\"stop_ignored\"}}\n\n",
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
				)
				return
			}
			writer.Header().Set("X-Stavrobot-Stop", "true")
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
			select {
			case <-finish:
			case <-request.Context().Done():
				return
			}
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		})
		steering := client.OpenSteering()
		recorder := &eventRecorder{}
		done := make(chan error, 1)
		go func() { done <- steering.Respond(context.Background(), 1, "work", recorder.emit) }()
		waitFor(t, func() bool { return len(recorder.snapshot()) >= 1 })
		result, err := steering.Stop(context.Background(), 1)
		if err != nil || result != provider.StopIgnored {
			t.Fatalf("stop = %v, %v", result, err)
		}
		close(finish)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("status", func(t *testing.T) {
		finish := make(chan struct{})
		client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
			var body struct {
				Messages []struct{ Content string }
			}
			json.NewDecoder(request.Body).Decode(&body)
			if body.Messages[0].Content == "/stop" {
				http.Error(writer, "private provider detail", http.StatusInternalServerError)
				return
			}
			writer.Header().Set("X-Stavrobot-Stop", "true")
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
			select {
			case <-finish:
			case <-request.Context().Done():
				return
			}
			stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		})
		steering := client.OpenSteering()
		recorder := &eventRecorder{}
		done := make(chan error, 1)
		go func() { done <- steering.Respond(context.Background(), 1, "work", recorder.emit) }()
		waitFor(t, func() bool { return len(recorder.snapshot()) >= 1 })
		_, err := steering.Stop(context.Background(), 1)
		if err == nil || !strings.Contains(err.Error(), "500") || strings.Contains(err.Error(), "private") {
			t.Fatalf("stop error = %v", err)
		}
		close(finish)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestSteeringStoppedEventBeforeStreamEnd(t *testing.T) {
	allowFinish := make(chan struct{})
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		stream(writer,
			"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
			"data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"content\":\"silent\"}}],\"stavrobot\":{\"event\":\"stopped\"}}\n\n",
		)
		select {
		case <-allowFinish:
		case <-request.Context().Done():
			return
		}
		stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})
	recorder := &eventRecorder{}
	done := make(chan error, 1)
	go func() { done <- client.OpenSteering().Respond(context.Background(), 1, "work", recorder.emit) }()
	waitFor(t, func() bool { return len(recorder.snapshot()) >= 2 })
	events := recorder.snapshot()
	if events[0].Kind != provider.SteeringStarted || events[1].Kind != provider.SteeringStopped || events[1].Request != 1 {
		t.Fatalf("events before stream end = %+v", events)
	}
	for _, event := range events {
		if event.Kind == provider.SteeringDelta {
			t.Fatalf("stopped event produced text: %+v", events)
		}
	}
	close(allowFinish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSteeringStopBodyTimeout(t *testing.T) {
	finishWork := make(chan struct{})
	client := newSteeringClient(t, func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Messages []struct{ Content string }
		}
		json.NewDecoder(request.Body).Decode(&body)
		if body.Messages[0].Content == "/stop" {
			stream(writer, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}]}\n\n")
			<-request.Context().Done()
			return
		}
		writer.Header().Set("X-Stavrobot-Stop", "true")
		stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
		select {
		case <-finishWork:
		case <-request.Context().Done():
			return
		}
		stream(writer, "data: {\"id\":\"chatcmpl-A\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})
	client.stopBodyTimeout = 50 * time.Millisecond
	steering := client.OpenSteering()
	recorder := &eventRecorder{}
	done := make(chan error, 1)
	go func() { done <- steering.Respond(context.Background(), 1, "work", recorder.emit) }()
	waitFor(t, func() bool { return len(recorder.snapshot()) >= 1 })
	started := time.Now()
	_, err := steering.Stop(context.Background(), 1)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("stop error = %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("stop took %v", elapsed)
	}
	close(finishWork)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestReadStopReply(t *testing.T) {
	cases := map[string]struct {
		stream string
		want   provider.StopResult
		ok     bool
	}{
		"stopped":    {"data: {\"stavrobot\":{\"event\":\"stopped\"}}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", provider.StopStopped, true},
		"ignored":    {"data: {\"stavrobot\":{\"event\":\"stop_ignored\"},\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", provider.StopIgnored, true},
		"no result":  {"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", 0, false},
		"incomplete": {"data: {\"stavrobot\":{\"event\":\"stopped\"}}\n\ndata: [DONE]\n\n", 0, false},
		"repeated":   {"data: {\"stavrobot\":{\"event\":\"stopped\"}}\n\ndata: {\"stavrobot\":{\"event\":\"stopped\"}}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", 0, false},
		"error":      {"data: {\"error\":{\"message\":\"secret\"}}\n\n", 0, false},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			result, err := readStopReply(strings.NewReader(test.stream))
			if (err == nil) != test.ok || (test.ok && result != test.want) {
				t.Fatalf("readStopReply = %v, %v", result, err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("error quotes provider: %v", err)
			}
		})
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
