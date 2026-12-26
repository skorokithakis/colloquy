package stavrobot

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := New(server.URL+"/v1/", "test-key", "test-model")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func stream(writer http.ResponseWriter, pieces ...string) {
	writer.Header().Set("Content-Type", "text/event-stream")
	for _, piece := range pieces {
		io.WriteString(writer, piece)
		writer.(http.Flusher).Flush()
	}
}

func TestRespondFragmentedStream(t *testing.T) {
	client := newClient(t, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		want := `{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":true}`
		if request.URL.Path != "/v1/chat/completions" || request.Header.Get("Authorization") != "Bearer test-key" || string(body) != want {
			t.Errorf("request: %s %s", request.URL.Path, body)
		}
		stream(writer,
			"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
			": keep-alive\n\n",
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"secret thought\"}}]}\n\n",
			"da", "ta: {\"choices\":[{\"delta\":{\"cont", "ent\":\"Hel\"}}]}\r\n", "\r\n",
			"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0}]}}]}\n\n",
			"data: {\"choices\":[{\"delta\":{\"content\":\"lo \xc3", "\xa9\"}}]}\n\n: keep-alive\n\n",
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		)
	})
	var got []string
	err := client.Respond(context.Background(), "hi", func() {}, func(text string) error {
		got = append(got, text)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Hel", "lo é"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRespondFailuresSubmitOnce(t *testing.T) {
	const partial = "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"
	refused := errors.New("refused")
	tests := map[string]struct {
		handler http.HandlerFunc
		emit    error
		want    string
	}{
		"status": {handler: func(writer http.ResponseWriter, _ *http.Request) {
			http.Error(writer, "no", http.StatusInternalServerError)
		}, want: "500"},
		"redirect": {handler: func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, "/elsewhere", http.StatusTemporaryRedirect)
		}, want: "307"},
		"error event": {handler: func(writer http.ResponseWriter, _ *http.Request) {
			stream(writer, partial, "data: {\"error\":{\"message\":\"boom\"}}\n\n")
		}, want: "reported an error"},
		"early end": {handler: func(writer http.ResponseWriter, _ *http.Request) {
			stream(writer, partial)
		}, want: "ended early"},
		"dropped connection": {handler: func(writer http.ResponseWriter, _ *http.Request) {
			stream(writer, partial)
			panic(http.ErrAbortHandler)
		}, want: "read Stavrobot reply"},
		"truncated reply": {handler: func(writer http.ResponseWriter, _ *http.Request) {
			stream(writer, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n")
		}, want: "incomplete"},
		"malformed event": {handler: func(writer http.ResponseWriter, _ *http.Request) {
			stream(writer, "data: {\n\n")
		}, want: "decode"},
		"emit fails": {handler: func(writer http.ResponseWriter, _ *http.Request) {
			stream(writer, partial)
		}, emit: refused, want: "refused"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			client := newClient(t, func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				io.Copy(io.Discard, request.Body)
				test.handler(writer, request)
			})
			err := client.Respond(context.Background(), "hi", func() {}, func(string) error { return test.emit })
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want an error containing %q", err, test.want)
			}
			if strings.Contains(err.Error(), "boom") {
				t.Fatalf("error quotes the server: %v", err)
			}
			if count := requests.Load(); count != 1 {
				t.Fatalf("sent %d requests", count)
			}
		})
	}
}

func TestRespondCancellation(t *testing.T) {
	client := newClient(t, func(writer http.ResponseWriter, request *http.Request) {
		io.Copy(io.Discard, request.Body)
		stream(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		<-request.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := client.Respond(ctx, "hi", func() {}, func(string) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestRespondAcceptedOnHeaders(t *testing.T) {
	client := newClient(t, func(writer http.ResponseWriter, request *http.Request) {
		io.Copy(io.Discard, request.Body)
		stream(writer, "")
		<-request.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := client.Respond(ctx, "hi", cancel, func(string) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestRespondHeaderTimeout(t *testing.T) {
	const timeout = 100 * time.Millisecond
	var requests atomic.Int32
	client := newClient(t, func(writer http.ResponseWriter, request *http.Request) {
		io.Copy(io.Discard, request.Body)
		if requests.Add(1) == 1 {
			<-request.Context().Done()
			return
		}
		stream(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		time.Sleep(3 * timeout)
		stream(writer, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})
	client.http.Transport.(*http.Transport).ResponseHeaderTimeout = timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ignore := func(string) error { return nil }

	accepted := false
	if err := client.Respond(ctx, "stalled", func() { accepted = true }, ignore); err == nil || accepted || ctx.Err() != nil {
		t.Fatalf("stalled request: error %v, accepted %t", err, accepted)
	}
	if err := client.Respond(ctx, "next", func() {}, ignore); err != nil {
		t.Fatalf("stream outlasting the header timeout: %v", err)
	}
	if count := requests.Load(); count != 2 {
		t.Fatalf("sent %d requests for 2 messages", count)
	}
}
