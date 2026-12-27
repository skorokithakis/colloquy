package soniox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/provider"
)

// fake serves one Soniox connection: it reads requests messages, checks the
// authentication, sends the responses, and then waits for the client to leave.
func fake(t *testing.T, requests int, responses ...string) (url string, received chan string) {
	t.Helper()
	received = make(chan string, requests)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("Authorization"); got != "Bearer key" {
			t.Errorf("Authorization = %q", got)
		}
		socket, err := websocket.Accept(writer, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		for range requests {
			_, message, err := socket.Read(request.Context())
			if err != nil {
				t.Error(err)
				return
			}
			received <- string(message)
		}
		for _, response := range responses {
			if err := socket.Write(request.Context(), websocket.MessageText, []byte(response)); err != nil {
				return
			}
		}
		socket.Read(request.Context())
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http"), received
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestRecognitionSeparatesStableTextFromTurnEnd(t *testing.T) {
	url, received := fake(t, 1,
		`{"tokens":[{"text":"Hel","is_final":false}]}`,
		`{"type":"pong"}`,
		`{"tokens":[{"text":"Hello","is_final":true},{"text":" the","is_final":false}]}`,
		`{"tokens":[{"text":" there","is_final":true},{"text":"<end>","is_final":true},{"text":" Γεια","is_final":false}]}`,
		`{"tokens":[{"text":" Γεια","is_final":true}]}`,
		`{"tokens":[{"text":"<end>","is_final":true}]}`,
		`{"tokens":[],"error_code":503,"error_type":"service_unavailable","error_message":"private words"}`,
	)
	recognizer, err := NewRecognizer("key", "")
	if err != nil {
		t.Fatal(err)
	}
	recognizer.URL = url
	ctx := testContext(t)
	stream, err := recognizer.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	want := `{"model":"stt-rt-v6","audio_format":"pcm_s16le","sample_rate":16000,"num_channels":1,"language_hints":["en","el"],"enable_endpoint_detection":true,"endpoint_sensitivity":-0.3}`
	if got := <-received; got != want {
		t.Errorf("configuration = %s", got)
	}

	for _, want := range []provider.Transcript{
		{Provisional: "Hel"},
		{Stable: "Hello", Provisional: " the"},
		{Stable: "Hello there", EndOfTurn: true},
		{Provisional: "Γεια"},
		{Stable: "Γεια"},
		{Stable: "Γεια", EndOfTurn: true},
	} {
		got, err := stream.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("Receive = %+v, want %+v", got, want)
		}
	}

	_, err = stream.Receive(ctx)
	if err == nil || !strings.Contains(err.Error(), "503") || strings.Contains(err.Error(), "service_unavailable") || strings.Contains(err.Error(), "private words") {
		t.Errorf("error = %v", err)
	}
}

func synthesizer(t *testing.T, url string) *Synthesizer {
	t.Helper()
	synthesizer, err := NewSynthesizer("key", "Adrian", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	synthesizer.URL = url
	return synthesizer
}

func TestSynthesisStreamsWholeSamples(t *testing.T) {
	url, received := fake(t, 2,
		`{"audio":"AQID","audio_end":false,"stream_id":"phrase"}`,
		`{"audio":"BA==","audio_end":true,"stream_id":"phrase"}`,
		`{"terminated":true,"stream_id":"phrase"}`,
	)
	var chunks []string
	err := synthesizer(t, url).Synthesize(testContext(t), "Καλημέρα, Bob.", func(pcm []byte) error {
		chunks = append(chunks, string(pcm))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"\x01\x02", "\x03\x04"}; !slices.Equal(chunks, want) {
		t.Errorf("chunks = %q", chunks)
	}
	want := `{"stream_id":"phrase","model":"tts-rt-v2","language":"el","voice":"Adrian","audio_format":"pcm_s16le","sample_rate":24000}`
	if got := <-received; got != want {
		t.Errorf("configuration = %s", got)
	}
	if got := <-received; got != `{"stream_id":"phrase","text":"Καλημέρα, Bob.","text_end":true}` {
		t.Errorf("text = %s", got)
	}
}

func TestPreparedConnectionCloseClosesUnusedSocket(t *testing.T) {
	accepted := make(chan struct{})
	closed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		socket, err := websocket.Accept(writer, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		close(accepted)
		if _, _, err := socket.Read(request.Context()); err == nil {
			t.Error("prepared connection received a message")
		}
		close(closed)
	}))
	t.Cleanup(server.Close)
	synth := synthesizer(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	prepared := synth.Prepare(testContext(t))
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("prepared connection did not open")
	}
	prepared.Close()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("unused prepared connection was not closed")
	}
}

func TestPreparedConnectionCloseDoesNotWaitForHandshake(t *testing.T) {
	requests := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests <- struct{}{}
		<-release
		socket, err := websocket.Accept(writer, request, nil)
		if err == nil {
			socket.CloseNow()
		}
	}))
	t.Cleanup(func() {
		unblock()
		server.Close()
	})
	synth := synthesizer(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	prepared := synth.Prepare(testContext(t))
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("prepared connection did not start dialling")
	}
	closed := make(chan struct{})
	go func() {
		prepared.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on the opening handshake")
	}
	unblock()
}

func TestPreparedConnectionFallsBackAfterOpenFailure(t *testing.T) {
	firstAttempt := make(chan struct{})
	var mu sync.Mutex
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		attempts++
		attempt := attempts
		mu.Unlock()
		if attempt == 1 {
			close(firstAttempt)
			http.Error(writer, "unavailable", http.StatusServiceUnavailable)
			return
		}
		socket, err := websocket.Accept(writer, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		for range 2 {
			if _, _, err := socket.Read(request.Context()); err != nil {
				t.Error(err)
				return
			}
		}
		for _, response := range []string{
			`{"audio":"AQI=","audio_end":true,"stream_id":"phrase"}`,
			`{"terminated":true,"stream_id":"phrase"}`,
		} {
			if err := socket.Write(request.Context(), websocket.MessageText, []byte(response)); err != nil {
				return
			}
		}
		socket.Read(request.Context())
	}))
	t.Cleanup(server.Close)
	synth := synthesizer(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	ctx := testContext(t)
	prepared := synth.Prepare(ctx)
	defer prepared.Close()
	select {
	case <-firstAttempt:
	case <-time.After(2 * time.Second):
		t.Fatal("prepared connection did not start dialling")
	}
	if err := prepared.Synthesize(ctx, "Hello", func([]byte) error { return nil }); err != nil {
		t.Fatalf("Synthesize returned %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 2 {
		t.Fatalf("dial attempts = %d, want 2", attempts)
	}
}

func TestPreparedConnectionWaitsInsteadOfDiallingAgain(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	requests := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests <- struct{}{}
		<-release
		socket, err := websocket.Accept(writer, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer socket.CloseNow()
		for range 2 {
			if _, _, err := socket.Read(request.Context()); err != nil {
				t.Error(err)
				return
			}
		}
		for _, response := range []string{
			`{"audio":"AQI=","audio_end":true,"stream_id":"phrase"}`,
			`{"terminated":true,"stream_id":"phrase"}`,
		} {
			if err := socket.Write(request.Context(), websocket.MessageText, []byte(response)); err != nil {
				return
			}
		}
		socket.Read(request.Context())
	}))
	t.Cleanup(func() {
		unblock()
		server.Close()
	})
	synth := synthesizer(t, "ws"+strings.TrimPrefix(server.URL, "http"))
	ctx := testContext(t)
	prepared := synth.Prepare(ctx)
	defer prepared.Close()
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("prepared connection did not start dialling")
	}
	done := make(chan error, 1)
	go func() {
		done <- prepared.Synthesize(ctx, "Hello", func([]byte) error { return nil })
	}()
	select {
	case <-requests:
		t.Fatal("dialled a second connection while the prepared one was opening")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Synthesize returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Synthesize did not finish")
	}
}

func TestSynthesisSendsSpeed(t *testing.T) {
	url, received := fake(t, 2,
		`{"audio":"AQI=","audio_end":true,"stream_id":"phrase"}`,
		`{"terminated":true,"stream_id":"phrase"}`,
	)
	synth, err := NewSynthesizer("key", "Adrian", "", 1.2)
	if err != nil {
		t.Fatal(err)
	}
	synth.URL = url
	if err := synth.Synthesize(testContext(t), "Hello", func([]byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	want := `{"stream_id":"phrase","model":"tts-rt-v2","language":"en","voice":"Adrian","audio_format":"pcm_s16le","sample_rate":24000,"speed":1.2}`
	if got := <-received; got != want {
		t.Errorf("configuration = %s", got)
	}
}

func TestSynthesisFailures(t *testing.T) {
	for name, responses := range map[string][]string{
		"provider error":    {`{"error_code":400,"error_type":"invalid_request"}`},
		"missing audio end": {`{"audio":"AQI="}`, `{"terminated":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			url, _ := fake(t, 2, responses...)
			err := synthesizer(t, url).Synthesize(testContext(t), "Hello", func([]byte) error { return nil })
			if err == nil {
				t.Error("Synthesize succeeded")
			}
		})
	}
}

func TestMalformedResponseIsNotQuoted(t *testing.T) {
	url, _ := fake(t, 2, `{"error_code":123456789012345678901234567890}`)
	err := synthesizer(t, url).Synthesize(testContext(t), "Hello", func([]byte) error { return nil })
	if err == nil || err.Error() != "decode soniox message: invalid response" {
		t.Errorf("error = %v", err)
	}
}

func TestSynthesisCancellation(t *testing.T) {
	url, _ := fake(t, 2, `{"audio":"AQI="}`)
	ctx, cancel := context.WithCancel(testContext(t))
	err := synthesizer(t, url).Synthesize(ctx, "Hello", func([]byte) error {
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v", err)
	}
}

func TestRegionSelectsTheHost(t *testing.T) {
	for region, host := range map[string]string{"": ".soniox.com", "eu": ".eu.soniox.com"} {
		recognizer, err := NewRecognizer("key", region)
		if err != nil {
			t.Fatal(err)
		}
		synthesizer, err := NewSynthesizer("key", "Adrian", region, 0)
		if err != nil {
			t.Fatal(err)
		}
		if recognizer.URL != "wss://stt-rt"+host+"/transcribe-websocket" || synthesizer.URL != "wss://tts-rt"+host+"/tts-websocket" {
			t.Errorf("region %q: %s, %s", region, recognizer.URL, synthesizer.URL)
		}
	}
	for _, region := range []string{"us", "EU", "evil.example/"} {
		if _, err := NewRecognizer("key", region); err == nil {
			t.Errorf("region %q was accepted", region)
		}
	}
}
