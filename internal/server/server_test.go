package server

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/protocol"
)

func start(t *testing.T, session SessionFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	handler, err := New("http://"+server.Listener.Addr().String(), fstest.MapFS{"index.html": {Data: []byte("page")}}, session)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = handler
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func dial(ctx context.Context, server *httptest.Server, origin string) (*websocket.Conn, *http.Response, error) {
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	return websocket.Dial(ctx, server.URL+"/session", &websocket.DialOptions{HTTPHeader: header})
}

func TestRejectsForeignRequests(t *testing.T) {
	server := start(t, func(context.Context, protocol.Connection) error {
		t.Error("session started")
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, origin := range []string{"", "http://evil.example", strings.Replace(server.URL, "http:", "https:", 1)} {
		_, response, err := dial(ctx, server, origin)
		if err == nil || response.StatusCode != http.StatusForbidden {
			t.Errorf("origin %q was not forbidden: %v", origin, err)
		}
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "rebound.example"
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("foreign host got %d", response.StatusCode)
	}
}

func TestSingleSessionRoundTrip(t *testing.T) {
	server := start(t, func(ctx context.Context, connection protocol.Connection) error {
		if err := connection.Send(ctx, protocol.Ready{}); err != nil {
			return err
		}
		for {
			message, err := connection.Receive(ctx)
			if err != nil {
				return err
			}
			switch message := message.(type) {
			case protocol.TextInput:
				err = connection.Send(ctx, protocol.ReplyDelta{Turn: 1, Text: message.Text})
			case protocol.Microphone:
				err = connection.SendAudio(ctx, 258, message.PCM)
			}
			if err != nil {
				return err
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	read := func(socket *websocket.Conn) string {
		t.Helper()
		_, frame, err := socket.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return string(frame)
	}
	connect := func() *websocket.Conn {
		t.Helper()
		socket, _, err := dial(ctx, server, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { socket.CloseNow() })
		return socket
	}

	first := connect()
	if got := read(first); got != `{"type":"session.ready","data":{}}` {
		t.Fatalf("ready = %s", got)
	}

	second := connect()
	_, _, err := second.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
		t.Fatalf("second session: %v", err)
	}

	if err := first.Write(ctx, websocket.MessageText, []byte(`{"type":"input.text","data":{"text":"γεια"}}`)); err != nil {
		t.Fatal(err)
	}
	if got := read(first); got != `{"type":"reply.delta","data":{"turn":1,"text":"γεια"}}` {
		t.Fatalf("reply = %s", got)
	}
	if err := first.Write(ctx, websocket.MessageBinary, []byte{7, 8}); err != nil {
		t.Fatal(err)
	}
	if got := read(first); got != "\x00\x00\x01\x02\x07\x08" {
		t.Fatalf("audio = %q", got)
	}

	if err := first.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	// The slot is released shortly after the close handshake, so retry until then.
	for {
		_, _, err := connect().Read(ctx)
		if err == nil {
			return
		}
		if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
			t.Fatalf("after release: %v", err)
		}
	}
}

// A browser that closes while the server is writing must not be logged as a
// failure, although the write's error is what ends the session.
func TestCloseDuringWriteIsNotAFailure(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	server := start(t, func(ctx context.Context, connection protocol.Connection) error {
		if err := connection.Send(ctx, protocol.Ready{}); err != nil {
			return err
		}
		if _, err := connection.Receive(ctx); err == nil {
			t.Error("expected the close")
		}
		return errors.New("write failed")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A session is accepted only once the one before it has been logged.
	accepted := func() *websocket.Conn {
		t.Helper()
		for {
			socket, _, err := dial(ctx, server, server.URL)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { socket.CloseNow() })
			_, _, err = socket.Read(ctx)
			if err == nil {
				return socket
			}
			if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
				t.Fatal(err)
			}
		}
	}
	if err := accepted().Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	accepted()
	log.SetOutput(os.Stderr)
	// Sessions left over from earlier tests may log here too.
	if strings.Contains(logged.String(), "write failed") {
		t.Errorf("logged %q", logged.String())
	}
}
