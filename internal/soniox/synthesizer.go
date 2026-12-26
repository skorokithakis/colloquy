package soniox

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unicode"

	"colloquy/internal/config"
	"colloquy/internal/protocol"
	"colloquy/internal/provider"
)

const (
	synthesisModel   = "tts-rt-v2"
	synthesisTimeout = 20 * time.Second
	// Each phrase has its own connection, so one identifier is enough.
	synthesisStream = "phrase"
)

// Synthesizer speaks English and Greek phrases with one voice. Each phrase uses
// its own connection, so that cancelling it cannot disturb another.
type Synthesizer struct {
	apiKey config.Secret
	voice  string
	// URL is the WebSocket endpoint. Tests point it at a local substitute.
	URL string
}

var _ provider.Synthesizer = (*Synthesizer)(nil)

// NewSynthesizer returns a synthesizer that authenticates with apiKey and
// speaks with voice, a built-in voice name or a cloned voice identifier. The key
// must belong to a project in region (empty for the US).
func NewSynthesizer(apiKey config.Secret, voice, region string) (*Synthesizer, error) {
	if apiKey == "" {
		return nil, errors.New("SONIOX_API_KEY is required")
	}
	if voice == "" {
		return nil, errors.New("SONIOX_VOICE is required")
	}
	url, err := endpoint("tts-rt", region, "tts-websocket")
	if err != nil {
		return nil, err
	}
	return &Synthesizer{apiKey: apiKey, voice: voice, URL: url}, nil
}

type synthesisConfig struct {
	StreamID    string `json:"stream_id"`
	Model       string `json:"model"`
	Language    string `json:"language"`
	Voice       string `json:"voice"`
	AudioFormat string `json:"audio_format"`
	SampleRate  int    `json:"sample_rate"`
}

type synthesisText struct {
	StreamID string `json:"stream_id"`
	Text     string `json:"text"`
	TextEnd  bool   `json:"text_end"`
}

type synthesisResponse struct {
	providerError
	Audio      []byte `json:"audio"`
	AudioEnd   bool   `json:"audio_end"`
	Terminated bool   `json:"terminated"`
}

// Synthesize implements provider.Synthesizer.
func (s *Synthesizer) Synthesize(ctx context.Context, text string, emit func(pcm []byte) error) error {
	err := s.synthesize(ctx, text, emit)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *Synthesizer) synthesize(ctx context.Context, text string, emit func(pcm []byte) error) error {
	socket, err := dial(ctx, s.URL, s.apiKey)
	if err != nil {
		return err
	}
	// Closing the connection also ends the stream at Soniox.
	defer socket.CloseNow()

	if err := writeJSON(ctx, socket, synthesisConfig{
		StreamID:    synthesisStream,
		Model:       synthesisModel,
		Language:    language(text),
		Voice:       s.voice,
		AudioFormat: "pcm_s16le",
		SampleRate:  protocol.OutputSampleRate,
	}); err != nil {
		return err
	}
	if err := writeJSON(ctx, socket, synthesisText{StreamID: synthesisStream, Text: text, TextEnd: true}); err != nil {
		return err
	}

	// A chunk may end in the middle of a sample.
	var partial []byte
	audioEnded := false
	for {
		var response synthesisResponse
		if err := readJSON(ctx, socket, synthesisTimeout, &response); err != nil {
			return err
		}
		if err := response.err(); err != nil {
			return err
		}
		pcm := append(partial, response.Audio...)
		whole := len(pcm) &^ 1
		pcm, partial = pcm[:whole], pcm[whole:]
		if len(pcm) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(pcm); err != nil {
				return fmt.Errorf("emit audio: %w", err)
			}
		}
		audioEnded = audioEnded || response.AudioEnd
		if response.Terminated {
			if !audioEnded || len(partial) != 0 {
				return errors.New("soniox ended the synthesis stream with incomplete audio")
			}
			return nil
		}
	}
}

// language picks the language Soniox requires for a stream. The phrase's main
// script decides, so that a stray Greek symbol or English name does not.
func language(text string) string {
	greek, latin := 0, 0
	for _, character := range text {
		switch {
		case unicode.Is(unicode.Greek, character):
			greek++
		case unicode.Is(unicode.Latin, character):
			latin++
		}
	}
	if greek > latin {
		return "el"
	}
	return "en"
}
