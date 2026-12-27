// Package stavrobot sends user messages to Stavrobot's OpenAI-compatible API
// and streams back the reply.
package stavrobot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"colloquy/internal/config"
	"colloquy/internal/provider"
)

// A single event can carry a whole reply, which is far longer than the
// bufio.Scanner default allows.
const maximumLineBytes = 1024 * 1024

// Waiting for response headers is bounded, so a stalled request fails instead
// of holding the assistant queue forever. A reply that is already streaming may
// take as long as it needs.
const responseHeaderTimeout = 30 * time.Second

// A stop control is a short request, so its whole body is bounded too.
const defaultStopBodyTimeout = 10 * time.Second

var _ provider.Responder = (*Client)(nil)

// Client is a provider.Responder backed by Stavrobot.
type Client struct {
	endpoint        string
	apiKey          config.Secret
	model           string
	http            *http.Client
	steer           bool
	stopBodyTimeout time.Duration
}

// New returns a client for the API at baseURL, which includes the version path,
// such as "https://stavrobot.example.com/v1". An empty model leaves the choice
// to Stavrobot.
func New(baseURL string, apiKey config.Secret, model string, steer bool) (*Client, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		// The URL is left out because it may contain a password.
		return nil, errors.New("STAVROBOT_URL must be an http(s) base URL without credentials or a query")
	}
	if apiKey.Reveal() == "" {
		return nil, errors.New("STAVROBOT_API_KEY is required")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	return &Client{
		endpoint:        parsed.JoinPath("chat/completions").String(),
		apiKey:          apiKey,
		model:           model,
		steer:           steer,
		stopBodyTimeout: defaultStopBodyTimeout,
		http: &http.Client{
			Transport: transport,
			// Following a 307 or 308 would submit the message a second time.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type completionRequest struct {
	Model    string    `json:"model,omitempty"`
	Messages []message `json:"messages"`
	Stream   bool      `json:"stream"`
}

// Respond implements provider.Responder. Stavrobot keeps the conversation
// history, so only the new message is sent. Errors omit everything the server
// wrote, because they are logged.
func (c *Client) Respond(ctx context.Context, text string, emit func(text string) error) error {
	response, err := c.sendCompletion(ctx, text, false, "")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	err = readReply(response.Body, emit)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

type chunk struct {
	ID      string    `json:"id"`
	Error   *struct{} `json:"error"`
	Choices []struct {
		// Only content is decoded, so reasoning and tool calls can never be
		// spoken.
		Delta struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Stavrobot *struct {
		Event   string `json:"event"`
		Request string `json:"request"`
		Into    string `json:"into"`
	} `json:"stavrobot"`
}

func (c *Client) sendCompletion(ctx context.Context, text string, steer bool, stopTarget string) (*http.Response, error) {
	body, err := json.Marshal(completionRequest{
		Model:    c.model,
		Messages: []message{{Role: "user", Content: text}},
		Stream:   true,
	})
	if err != nil {
		return nil, fmt.Errorf("encode Stavrobot request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build Stavrobot request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey.Reveal())
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	if steer {
		request.Header.Set("X-Stavrobot-Steer", "true")
	}
	if stopTarget != "" {
		request.Header.Set("X-Stavrobot-Stop", stopTarget)
	}
	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Only network errors are known not to quote the response.
		var network *net.OpError
		if errors.As(err, &network) {
			return nil, fmt.Errorf("send message to Stavrobot: %w", network)
		}
		return nil, errors.New("send message to Stavrobot: request failed")
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("Stavrobot answered with status %d", response.StatusCode)
	}
	return response, nil
}

type sseScanner struct {
	scanner *bufio.Scanner
	data    []string
}

func newSSEScanner(body io.Reader) *sseScanner {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, maximumLineBytes)
	return &sseScanner{scanner: scanner}
}

// next returns one complete data event. Comment lines and fields other than
// data are ignored.
func (s *sseScanner) next() (string, bool, error) {
	for s.scanner.Scan() {
		line := s.scanner.Text()
		if value, found := strings.CutPrefix(line, "data:"); found {
			s.data = append(s.data, strings.TrimPrefix(value, " "))
			continue
		}
		if line != "" || s.data == nil {
			continue
		}
		event := strings.Join(s.data, "\n")
		s.data = nil
		return event, true, nil
	}
	if err := s.scanner.Err(); err != nil {
		return "", false, err
	}
	return "", false, nil
}

func decodeStavrobotEvent(event string) (chunk, error) {
	var decoded chunk
	if err := json.Unmarshal([]byte(event), &decoded); err != nil {
		return chunk{}, errors.New("decode Stavrobot event: invalid JSON")
	}
	if decoded.Error != nil {
		return chunk{}, errors.New("Stavrobot reported an error")
	}
	return decoded, nil
}

func (c chunk) finishReason() string {
	if len(c.Choices) > 0 {
		return c.Choices[0].FinishReason
	}
	return ""
}

// readReply consumes a server-sent event stream. Comment lines, which Stavrobot
// sends as keepalives, and fields other than data are ignored.
func readReply(body io.Reader, emit func(text string) error) error {
	events := newSSEScanner(body)
	finishReason := ""
	for {
		event, ok, err := events.next()
		if err != nil {
			return errors.New("read Stavrobot reply: stream failed")
		}
		if !ok {
			return fmt.Errorf("Stavrobot reply ended early: %w", io.ErrUnexpectedEOF)
		}
		if event == "[DONE]" {
			if finishReason != "stop" {
				return errors.New("Stavrobot reply is incomplete")
			}
			return nil
		}
		decoded, err := decodeStavrobotEvent(event)
		if err != nil {
			return err
		}
		if len(decoded.Choices) == 0 {
			continue
		}
		choice := decoded.Choices[0]
		if choice.Delta.Content != "" {
			if err := emit(choice.Delta.Content); err != nil {
				return fmt.Errorf("deliver reply text: %w", err)
			}
		}
		if choice.FinishReason != "" {
			finishReason = choice.FinishReason
		}
	}
}
