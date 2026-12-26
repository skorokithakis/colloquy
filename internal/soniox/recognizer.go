package soniox

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/config"
	"colloquy/internal/protocol"
	"colloquy/internal/provider"
)

const (
	recognitionModel = "stt-rt-v6"
	// The token Soniox sends when endpoint detection finds the end of a turn.
	endToken = "<end>"
	// Soniox recommends pinging every quarter of its 20 second idle timeout.
	// Pings also keep the stream open while the microphone is off.
	pingInterval   = 5 * time.Second
	receiveTimeout = 4 * pingInterval
	// From -1 to 1. At the default of 0 Soniox sometimes ends a turn at a short
	// pause in the middle of an unfinished sentence. See
	// https://soniox.com/docs/stt/rt/endpoint-detection
	endpointSensitivity = -0.3
)

// Recognizer transcribes English and Greek speech.
type Recognizer struct {
	apiKey config.Secret
	// URL is the WebSocket endpoint. Tests point it at a local substitute.
	URL string
}

var _ provider.Recognizer = (*Recognizer)(nil)

// NewRecognizer returns a recognizer that authenticates with apiKey, which must
// belong to a project in region (empty for the US).
func NewRecognizer(apiKey config.Secret, region string) (*Recognizer, error) {
	if apiKey == "" {
		return nil, errors.New("SONIOX_API_KEY is required")
	}
	url, err := endpoint("stt-rt", region, "transcribe-websocket")
	if err != nil {
		return nil, err
	}
	return &Recognizer{apiKey: apiKey, URL: url}, nil
}

type recognitionConfig struct {
	Model                   string   `json:"model"`
	AudioFormat             string   `json:"audio_format"`
	SampleRate              int      `json:"sample_rate"`
	Channels                int      `json:"num_channels"`
	LanguageHints           []string `json:"language_hints"`
	EnableEndpointDetection bool     `json:"enable_endpoint_detection"`
	EndpointSensitivity     float64  `json:"endpoint_sensitivity"`
}

// Open starts a recognition stream. Soniox reports a rejected key or
// configuration from the first Receive, not from Open. Cancelling the context of
// any SendAudio or Receive call closes the stream.
func (r *Recognizer) Open(ctx context.Context) (provider.RecognitionStream, error) {
	socket, err := dial(ctx, r.URL, r.apiKey)
	if err != nil {
		return nil, err
	}
	if err := writeJSON(ctx, socket, recognitionConfig{
		Model:                   recognitionModel,
		AudioFormat:             "pcm_s16le",
		SampleRate:              protocol.InputSampleRate,
		Channels:                1,
		LanguageHints:           []string{"en", "el"},
		EnableEndpointDetection: true,
		EndpointSensitivity:     endpointSensitivity,
	}); err != nil {
		socket.CloseNow()
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stream := &recognitionStream{socket: socket, cancel: cancel}
	go stream.keepAlive(ctx)
	return stream, nil
}

// recognitionStream's transcript state belongs to the goroutine in Receive.
type recognitionStream struct {
	socket *websocket.Conn
	cancel context.CancelFunc

	stable  string
	last    provider.Transcript
	pending []provider.Transcript
}

func (s *recognitionStream) keepAlive(ctx context.Context) {
	defer s.socket.CloseNow()
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := writeJSON(ctx, s.socket, map[string]string{"type": "ping"}); err != nil {
				return
			}
		}
	}
}

func (s *recognitionStream) SendAudio(ctx context.Context, pcm []byte) error {
	if err := s.socket.Write(ctx, websocket.MessageBinary, pcm); err != nil {
		return transportError("send audio to soniox", err)
	}
	return nil
}

type recognitionResponse struct {
	providerError
	Type   string `json:"type"`
	Tokens []struct {
		Text  string `json:"text"`
		Final bool   `json:"is_final"`
	} `json:"tokens"`
	Finished bool `json:"finished"`
}

func (s *recognitionStream) Receive(ctx context.Context) (provider.Transcript, error) {
	for len(s.pending) == 0 {
		var response recognitionResponse
		if err := readJSON(ctx, s.socket, receiveTimeout, &response); err != nil {
			return provider.Transcript{}, err
		}
		if err := response.err(); err != nil {
			return provider.Transcript{}, err
		}
		if response.Finished {
			return provider.Transcript{}, errors.New("soniox ended the recognition stream")
		}
		if response.Type != "pong" {
			s.apply(response)
		}
	}
	transcript := s.pending[0]
	s.pending = s.pending[1:]
	return transcript, nil
}

// apply queues the transcripts that a response produces. Soniox sends each final
// token once, and replaces all non-final tokens in every response. One response
// can end an utterance and begin the next.
func (s *recognitionStream) apply(response recognitionResponse) {
	var provisional string
	for _, token := range response.Tokens {
		switch {
		case token.Text == endToken:
			turn := provider.Transcript{Stable: strings.TrimSpace(s.stable), EndOfTurn: true}
			if turn.Stable != "" || s.last != (provider.Transcript{}) {
				s.pending = append(s.pending, turn)
			}
			s.stable, provisional, s.last = "", "", provider.Transcript{}
		case token.Final:
			s.stable += token.Text
		default:
			provisional += token.Text
		}
	}

	current := provider.Transcript{Stable: strings.TrimLeft(s.stable, " "), Provisional: provisional}
	if current.Stable == "" {
		current.Provisional = strings.TrimLeft(provisional, " ")
	}
	if current != s.last {
		s.pending = append(s.pending, current)
		s.last = current
	}
}

func (s *recognitionStream) Close() error {
	s.cancel()
	// The keepalive goroutine also closes the socket, so a second close is not
	// a failure worth reporting.
	s.socket.CloseNow()
	return nil
}
