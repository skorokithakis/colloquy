package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/config"
)

// steeringCall is one request to the substitute Stavrobot, answered by the test.
type steeringCall struct {
	message, stopTarget string
	send                chan string // An empty string ends the response.
	abandoned           chan struct{}
}

// write sends one completion chunk. extra holds further top-level members.
func (c steeringCall) write(id, delta, finish, extra string) {
	c.send <- `data: {"id":"` + id + `","choices":[{"delta":{` + delta + `},"finish_reason":` + finish + `}]` + extra + "}\n\n"
}

func (c steeringCall) done(id, extra string) {
	c.write(id, "", `"stop"`, extra)
	c.send <- "data: [DONE]\n\n"
	c.send <- ""
}

func startSteeringApplication(t *testing.T) (chan steeringCall, *browser) {
	t.Helper()
	calls := make(chan steeringCall, 10)
	assistant := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		call := steeringCall{body.Messages[0].Content, request.Header.Get("X-Stavrobot-Stop"), make(chan string), make(chan struct{})}
		defer close(call.abandoned)
		writer.Header().Set("X-Stavrobot-Stop", "true")
		calls <- call
		for {
			select {
			case data := <-call.send:
				if data == "" {
					return
				}
				io.WriteString(writer, data)
				writer.(http.Flusher).Flush()
			case <-request.Context().Done():
				return
			}
		}
	}))
	// Registered first, so it runs after the application has let go of its streams.
	t.Cleanup(assistant.Close)
	_, origin := startApplicationWith(t, func(string) (config.Config, error) {
		return config.Config{
			SonioxAPIKey:    "key",
			SonioxVoice:     "voice",
			StavrobotURL:    assistant.URL + "/v1",
			StavrobotAPIKey: "key",
			StavrobotSteer:  true,
		}, nil
	})
	return calls, connect(t, origin)
}

// submit types a message and starts the reply stream the assistant opens for it.
func submit(t *testing.T, calls chan steeringCall, b *browser, text, id string) steeringCall {
	t.Helper()
	b.typeText(text)
	call := nextCall(t, calls)
	if call.message != text {
		t.Fatalf("Stavrobot received %q, want %q", call.message, text)
	}
	call.write(id, `"role":"assistant"`, "null", "")
	return call
}

func nextCall(t *testing.T, calls chan steeringCall) steeringCall {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(5 * time.Second):
		t.Fatal("Stavrobot was not called")
		return steeringCall{}
	}
}

func (b *browser) awaitReplyEnd(turn uint32) {
	b.t.Helper()
	if got := b.await("reply.end").Data.Turn; got != turn {
		b.t.Fatalf("reply.end for turn %d, want %d", got, turn)
	}
}

func (b *browser) awaitDelta(turn uint32, text string) {
	b.t.Helper()
	if got := b.await("reply.delta").Data; got.Turn != turn || got.Text != text {
		b.t.Fatalf("reply.delta = %d %q, want %d %q", got.Turn, got.Text, turn, text)
	}
}

// Two corrections join a reply that is busy with a tool. Their streams and the
// original one are independent, so either may report the merge first.
func TestSteeringMergesCorrectionsInEitherOrder(t *testing.T) {
	for _, markersFirst := range []bool{true, false} {
		name := map[bool]string{true: "markers first", false: "acknowledgements first"}[markersFirst]
		t.Run(name, func(t *testing.T) {
			calls, b := startSteeringApplication(t)
			first := submit(t, calls, b, "build it", "A")
			second := submit(t, calls, b, "use tabs", "B")
			third := submit(t, calls, b, "in blue", "C")

			merge := func() {
				for _, correction := range []string{"B", "C"} {
					first.write("A", "", "null", `,"stavrobot":{"event":"steering_applied","request":"`+correction+`"}`)
				}
				first.write("A", `"content":"Done in blue with tabs. "`, "null", "")
			}
			acknowledge := func() {
				second.done("B", `,"stavrobot":{"event":"steered","into":"A"}`)
				third.done("C", `,"stavrobot":{"event":"steered","into":"A"}`)
			}
			if markersFirst {
				merge()
				acknowledge()
			} else {
				acknowledge()
				merge()
			}
			b.awaitReplyEnd(1)
			b.awaitReplyEnd(2)
			b.awaitDelta(3, "Done in blue with tabs. ")
			if got := b.await("segment.start").Data; got.Turn != 3 || got.Text != "Done in blue with tabs." {
				t.Fatalf("spoken = %+v", got)
			}
			first.done("A", "")
			b.awaitReplyEnd(3)
			if len(calls) != 0 {
				t.Error("a message was sent twice")
			}
		})
	}
}

func TestSteeringLateCorrectionSurvivesFailure(t *testing.T) {
	calls, b := startSteeringApplication(t)
	first := submit(t, calls, b, "build it", "A")
	second := submit(t, calls, b, "too late", "B")
	second.write("B", `"content":"Its own answer. "`, "null", "")
	second.done("B", "")
	b.awaitDelta(2, "Its own answer. ")
	b.awaitReplyEnd(2)

	first.send <- "" // The stream breaks off.
	if got := b.await("error").Data.Component; got != "responder" {
		t.Fatalf("component = %q", got)
	}
	b.awaitReplyEnd(1)
	if len(calls) != 0 {
		t.Error("a message was sent again")
	}
}

func TestSteeringCancelThenDisconnect(t *testing.T) {
	calls, b := startSteeringApplication(t)
	first := submit(t, calls, b, "long job", "A")
	second := submit(t, calls, b, "correction", "B")

	b.send(`{"type":"input.cancel","data":{"turn":1}}`)
	control := nextCall(t, calls)
	if control.message != "/stop" || control.stopTarget != "A" {
		t.Fatalf("control = %q for %q", control.message, control.stopTarget)
	}
	control.done("stop", `,"stavrobot":{"event":"stopped"}`)
	b.awaitReplyEnd(1)
	// The unconfirmed correction is not inferred to be steered; it ends only
	// when its own stream reports stopped.
	second.done("B", `,"stavrobot":{"event":"stopped"}`)
	b.awaitReplyEnd(2)
	abandoned := []chan struct{}{first.abandoned, second.abandoned}

	// The session carries on, and closing it releases what is still running.
	next := submit(t, calls, b, "next job", "C")
	b.socket.Close(websocket.StatusNormalClosure, "")
	for _, channel := range append(abandoned, next.abandoned) {
		select {
		case <-channel:
		case <-time.After(5 * time.Second):
			t.Fatal("a reply stream was not released")
		}
	}
	if len(calls) != 0 {
		t.Error("disconnecting sent another request")
	}
}
