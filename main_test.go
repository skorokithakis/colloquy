package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/config"
	"colloquy/internal/server"
)

const providerDetail = "private provider detail"

// simulation stands in for Soniox and Stavrobot.
type simulation struct {
	recognition chan string // Responses for the recognizer to send.
	messages    chan string // What Stavrobot was asked.
	released    chan string // Provider requests that the application abandoned.
	nextID      atomic.Uint32
}

func (s *simulation) recognize(writer http.ResponseWriter, request *http.Request) {
	socket, err := websocket.Accept(writer, request, nil)
	if err != nil {
		return
	}
	defer socket.CloseNow()
	ctx, cancel := context.WithCancel(request.Context())
	go func() {
		defer cancel()
		for {
			if _, _, err := socket.Read(ctx); err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			s.released <- "recognition"
			return
		case response := <-s.recognition:
			if socket.Write(ctx, websocket.MessageText, []byte(response)) != nil {
				return
			}
		}
	}
}

func (s *simulation) synthesize(writer http.ResponseWriter, request *http.Request) {
	socket, err := websocket.Accept(writer, request, nil)
	if err != nil {
		return
	}
	defer socket.CloseNow()
	var text struct{ Text string }
	for range 2 {
		_, frame, err := socket.Read(request.Context())
		if err != nil || json.Unmarshal(frame, &text) != nil {
			return
		}
	}
	responses := []string{`{"audio":"AQI=","audio_end":true}`, `{"terminated":true}`}
	switch {
	case strings.Contains(text.Text, "Unspeakable"):
		responses = []string{`{"audio":"AQI="}`, `{"error_code":500,"error_message":"` + providerDetail + `"}`}
	case strings.Contains(text.Text, "Endless"):
		responses = []string{`{"audio":"AQI="}`}
	}
	for _, response := range responses {
		if socket.Write(request.Context(), websocket.MessageText, []byte(response)) != nil {
			return
		}
	}
	socket.Read(request.Context())
	if strings.Contains(text.Text, "Endless") {
		s.released <- "synthesis"
	}
}

func (s *simulation) respond(writer http.ResponseWriter, request *http.Request) {
	var body struct{ Messages []struct{ Content string } }
	if err := json.NewDecoder(request.Body).Decode(&body); err != nil || len(body.Messages) != 1 {
		http.Error(writer, "bad request", http.StatusBadRequest)
		return
	}
	message := body.Messages[0].Content
	s.messages <- message
	replies := map[string]string{"fail speech": "Unspeakable. ", "keep talking": "Endless. "}
	reply, found := replies[message]
	if !found {
		reply = "Reply to " + message + ". "
	}
	if message == "fail reply" {
		http.Error(writer, providerDetail, http.StatusInternalServerError)
		return
	}
	id := fmt.Sprintf("chatcmpl-%d", s.nextID.Add(1))
	content, _ := json.Marshal(reply)
	io.WriteString(writer, ": keepalive\n\ndata: {\"id\":\""+id+"\",\"choices\":[{\"delta\":{\"content\":"+string(content)+"}}]}\n\n")
	writer.(http.Flusher).Flush()
	if message == "keep talking" {
		<-request.Context().Done()
		s.released <- "reply"
		return
	}
	io.WriteString(writer, "data: {\"id\":\""+id+"\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}

func startApplication(t *testing.T) (*simulation, string) {
	t.Helper()
	return startApplicationWith(t, func(stavrobotURL string) (config.Config, error) {
		return config.Config{
			SonioxAPIKey:    "key",
			SonioxVoice:     "voice",
			StavrobotURL:    stavrobotURL,
			StavrobotAPIKey: "key",
		}, nil
	})
}

func startApplicationWith(t *testing.T, configure func(stavrobotURL string) (config.Config, error)) (*simulation, string) {
	t.Helper()
	s := &simulation{
		recognition: make(chan string),
		messages:    make(chan string, 20),
		released:    make(chan string, 20),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/recognize", s.recognize)
	mux.HandleFunc("/synthesize", s.synthesize)
	mux.HandleFunc("/v1/chat/completions", s.respond)
	substitutes := httptest.NewServer(mux)
	t.Cleanup(substitutes.Close)

	settings, err := configure(substitutes.URL + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	services, err := newProviders(settings)
	if err != nil {
		t.Fatal(err)
	}
	socketURL := "ws" + strings.TrimPrefix(substitutes.URL, "http")
	services.recognizer.URL = socketURL + "/recognize"
	services.synthesizer.URL = socketURL + "/synthesize"

	application := httptest.NewUnstartedServer(nil)
	origin := "http://" + application.Listener.Addr().String()
	application.Config.Handler, err = newHandler(origin, settings.Token, services, settings.TurnGrace)
	if err != nil {
		t.Fatal(err)
	}
	application.Config.ReadTimeout = server.ReadTimeout
	application.Config.ReadHeaderTimeout = server.ReadTimeout
	application.Start()
	t.Cleanup(application.Close)
	return s, origin
}

type frame struct {
	Type string
	Data struct {
		Turn, Segment, ThroughSegment uint32
		Text, Source                  string
		Component, Message            string
		Calls                         []struct{ ID, Name, Arguments string }
	}
}

type browser struct {
	t      *testing.T
	ctx    context.Context
	socket *websocket.Conn
	// unclaimed holds frames that arrived while another type was awaited,
	// because reply text and audio are not ordered relative to each other.
	unclaimed []frame
}

func connect(t *testing.T, origin string) *browser {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	socket, _, err := websocket.Dial(ctx, origin+"/session", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.CloseNow() })
	b := &browser{t: t, ctx: ctx, socket: socket}
	b.await("session.ready")
	return b
}

func (b *browser) await(kind string) frame {
	b.t.Helper()
	for index, f := range b.unclaimed {
		if f.Type == kind {
			b.unclaimed = append(b.unclaimed[:index], b.unclaimed[index+1:]...)
			return f
		}
	}
	for {
		messageType, data, err := b.socket.Read(b.ctx)
		if err != nil {
			b.t.Fatalf("awaiting %s: %v; unclaimed %+v", kind, err, b.unclaimed)
		}
		var f frame
		if messageType == websocket.MessageBinary {
			f.Type, f.Data.Segment = "audio", binary.BigEndian.Uint32(data)
		} else if err := json.Unmarshal(data, &f); err != nil {
			b.t.Fatal(err)
		}
		if strings.Contains(string(data), providerDetail) {
			b.t.Fatalf("provider detail reached the browser: %s", data)
		}
		if f.Type == kind {
			return f
		}
		b.unclaimed = append(b.unclaimed, f)
	}
}

func (b *browser) send(message string) {
	b.t.Helper()
	if err := b.socket.Write(b.ctx, websocket.MessageText, []byte(message)); err != nil {
		b.t.Fatal(err)
	}
}

func (b *browser) speak() {
	b.t.Helper()
	if err := b.socket.Write(b.ctx, websocket.MessageBinary, make([]byte, 640)); err != nil {
		b.t.Fatal(err)
	}
}

func (b *browser) typeText(text string) {
	b.t.Helper()
	b.send(`{"type":"input.text","data":{"text":"` + text + `"}}`)
}

func receive(t *testing.T, channel <-chan string) string {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
		return ""
	}
}

func TestEmbeddedPage(t *testing.T) {
	_, origin := startApplication(t)
	for path, contentType := range map[string]string{
		"/":                   "text/html",
		"/app.js":             "text/javascript",
		"/capture-worklet.js": "text/javascript",
	} {
		response, err := http.Get(origin + path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), contentType) {
			t.Errorf("%s: %s %s", path, response.Status, response.Header.Get("Content-Type"))
		}
	}
}

func TestTokenFromSettingsProtectsPageAndSession(t *testing.T) {
	token := strings.Repeat("a", config.MinimumTokenLength)
	_, origin := startApplicationWith(t, func(stavrobotURL string) (config.Config, error) {
		return config.Config{
			SonioxAPIKey:    "key",
			SonioxVoice:     "voice",
			StavrobotURL:    stavrobotURL,
			StavrobotAPIKey: "key",
			Token:           config.Secret(token),
		}, nil
	})
	response, err := http.Get(origin + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `action="/login"`) {
		t.Fatalf("page did not show login form: %s", body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, response, err = websocket.Dial(ctx, origin+"/session", &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {origin}},
	})
	if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated dial = %v, response %v", err, response)
	}

	loginRequest, err := http.NewRequest(http.MethodPost, origin+"/login", strings.NewReader("token=wrong"))
	if err != nil {
		t.Fatal(err)
	}
	loginRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRequest.Header.Set("Origin", origin)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err = client.Do(loginRequest)
	if err != nil {
		t.Fatal(err)
	}
	body, err = io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), `role="alert"`) ||
		!strings.Contains(string(body), "Incorrect token.") || strings.Contains(string(body), token) {
		t.Fatalf("failed login = %d %s", response.StatusCode, body)
	}
}

func TestListenPinsLocalhostToLoopback(t *testing.T) {
	listener, err := listen("localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !address.IP.IsLoopback() {
		t.Fatalf("localhost listened on %v", listener.Addr())
	}
}

func TestTypedSpokenAndCorrectedTurns(t *testing.T) {
	s, origin := startApplication(t)
	b := connect(t, origin)

	b.typeText("hello")
	if got := b.await("turn.submitted").Data; got.Source != "typed" || got.Text != "hello" {
		t.Fatalf("turn = %+v", got)
	}
	b.await("segment.start")
	b.await("audio")
	b.await("segment.end")
	b.await("reply.end")

	// The first reply is still unplayed when the user speaks over it.
	b.send(`{"type":"speech.started"}`)
	b.speak()
	s.recognition <- `{"tokens":[{"text":"Όχι, αύριο","is_final":false}]}`
	if got := b.await("playback.cancel").Data.ThroughSegment; got != 1 {
		t.Fatalf("cancelled through %d", got)
	}
	b.send(`{"type":"speech.ended"}`)
	b.await("playback.resume")
	s.recognition <- `{"tokens":[{"text":"Όχι, αύριο","is_final":true},{"text":"<end>","is_final":true}]}`
	if got := b.await("turn.submitted").Data; got.Source != "speech" || got.Text != "Όχι, αύριο" {
		t.Fatalf("turn = %+v", got)
	}
	if got := b.await("segment.start").Data; got.Segment != 2 || got.Turn != 2 {
		t.Fatalf("segment = %+v", got)
	}

	for _, want := range []string{"hello", "Όχι, αύριο"} {
		if got := receive(t, s.messages); got != want {
			t.Errorf("Stavrobot received %q, want %q", got, want)
		}
	}
	if len(s.messages) != 0 {
		t.Error("a message was sent twice")
	}
}

func TestStopIsOrdinaryTypedText(t *testing.T) {
	s, origin := startApplication(t)
	b := connect(t, origin)

	b.typeText("/stop")
	if got := b.await("turn.submitted").Data; got.Source != "typed" || got.Text != "/stop" {
		t.Fatalf("turn = %+v", got)
	}
	var reply strings.Builder
	for reply.String() != "Reply to /stop. " {
		reply.WriteString(b.await("reply.delta").Data.Text)
	}
	b.await("reply.end")
	if got := receive(t, s.messages); got != "/stop" {
		t.Fatalf("Stavrobot received %q, want %q", got, "/stop")
	}
}

func TestDemoModeNeverCallsStavrobot(t *testing.T) {
	s, origin := startApplicationWith(t, func(stavrobotURL string) (config.Config, error) {
		t.Setenv("SONIOX_API_KEY", "key")
		t.Setenv("SONIOX_VOICE", "voice")
		t.Setenv("SONIOX_REGION", "")
		t.Setenv("COLLOQUY_ADDRESS", "")
		t.Setenv("COLLOQUY_ORIGIN", "")
		t.Setenv("COLLOQUY_TOKEN", "")
		t.Setenv("STAVROBOT_URL", stavrobotURL)
		t.Setenv("STAVROBOT_API_KEY", "key")
		return loadSettings([]string{"--demo"})
	})
	b := connect(t, origin)

	b.typeText("hello")
	var reply strings.Builder
	for reply.String() != "You said: hello" {
		reply.WriteString(b.await("reply.delta").Data.Text)
	}
	b.await("reply.end")
	b.await("segment.start")
	if len(s.messages) != 0 {
		t.Error("Stavrobot was called in demo mode")
	}
}

func TestProviderFailures(t *testing.T) {
	s, origin := startApplication(t)
	b := connect(t, origin)

	b.typeText("fail reply")
	if got := b.await("error").Data.Component; got != "responder" {
		t.Fatalf("component = %q", got)
	}
	b.await("reply.end")

	b.typeText("fail speech")
	b.await("segment.end")
	if got := b.await("error").Data.Component; got != "synthesizer" {
		t.Fatalf("component = %q", got)
	}

	b.speak()
	s.recognition <- `{"error_code":503,"error_message":"` + providerDetail + `"}`
	if got := b.await("error").Data.Component; got != "recognizer" {
		t.Fatalf("component = %q", got)
	}

	b.typeText("still here")
	for b.await("segment.start").Data.Turn != 3 {
	}
}

func TestSteeringAlwaysOnFromSettings(t *testing.T) {
	calls, b := startSteeringApplicationWith(t, func(stavrobotURL string) (config.Config, error) {
		t.Setenv("SONIOX_API_KEY", "key")
		t.Setenv("SONIOX_VOICE", "voice")
		t.Setenv("SONIOX_REGION", "")
		t.Setenv("COLLOQUY_ADDRESS", "")
		t.Setenv("COLLOQUY_ORIGIN", "")
		t.Setenv("COLLOQUY_TOKEN", "")
		t.Setenv("STAVROBOT_URL", stavrobotURL)
		t.Setenv("STAVROBOT_API_KEY", "key")
		return loadSettings(nil)
	})
	b.typeText("keep talking")
	first := nextCall(t, calls)
	if first.message != "keep talking" || first.steerHeader != "true" {
		t.Fatalf("first request = %q with X-Stavrobot-Steer %q", first.message, first.steerHeader)
	}
	first.write(t, "A", `"role":"assistant"`, "null", "")

	b.typeText("meanwhile")
	second := nextCall(t, calls)
	if second.message != "meanwhile" || second.steerHeader != "true" {
		t.Fatalf("second request = %q with X-Stavrobot-Steer %q", second.message, second.steerHeader)
	}

	first.write(t, "A", `"content":"Still here. "`, "null", "")
	b.awaitDelta(1, "Still here. ")
}

func TestDisconnectReleasesProviders(t *testing.T) {
	s, origin := startApplication(t)
	b := connect(t, origin)
	b.speak()
	// A transcript shows that the recognition stream is open.
	s.recognition <- `{"tokens":[{"text":"um","is_final":false}]}`
	b.await("transcript")
	b.typeText("keep talking")
	b.await("audio")

	b.socket.Close(websocket.StatusNormalClosure, "")
	released := map[string]bool{}
	for range 3 {
		released[receive(t, s.released)] = true
	}
	if len(released) != 3 {
		t.Fatalf("released %v", released)
	}
	awaitFreeSlot(t, origin)
}

// awaitFreeSlot retries because the server frees the session slot only after it
// has finished tearing down, which nothing announces.
func awaitFreeSlot(t *testing.T, origin string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		socket, _, err := websocket.Dial(ctx, origin+"/session", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = socket.Read(ctx)
		socket.CloseNow()
		if err == nil {
			return
		}
		if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestContinuesAfterResponderFailure(t *testing.T) {
	s, origin := startApplication(t)
	b := connect(t, origin)
	b.typeText("fail reply")
	b.typeText("after failure")
	if got := b.await("error").Data.Component; got != "responder" {
		t.Fatalf("component = %q", got)
	}
	for b.await("reply.end").Data.Turn != 1 {
	}
	b.await("reply.delta")
	for b.await("reply.end").Data.Turn != 2 {
	}
	for _, want := range []string{"fail reply", "after failure"} {
		if got := receive(t, s.messages); got != want {
			t.Errorf("Stavrobot received %q, want %q", got, want)
		}
	}
	if len(s.messages) != 0 {
		t.Error("a message was sent twice")
	}
}
