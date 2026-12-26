package soniox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
	synthesizer, err := NewSynthesizer("key", "Adrian", "")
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
		synthesizer, err := NewSynthesizer("key", "Adrian", region)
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
