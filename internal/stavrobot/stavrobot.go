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

var _ provider.Responder = (*Client)(nil)

// Client is a provider.Responder backed by Stavrobot.
type Client struct {
	endpoint string
	apiKey   config.Secret
	model    string
	http     *http.Client
}

// New returns a client for the API at baseURL, which includes the version path,
// such as "https://stavrobot.example.com/v1". An empty model leaves the choice
// to Stavrobot.
func New(baseURL string, apiKey config.Secret, model string) (*Client, error) {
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
		endpoint: parsed.JoinPath("chat/completions").String(),
		apiKey:   apiKey,
		model:    model,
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
	body, err := json.Marshal(completionRequest{
		Model:    c.model,
		Messages: []message{{Role: "user", Content: text}},
		Stream:   true,
	})
	if err != nil {
		return fmt.Errorf("encode Stavrobot request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build Stavrobot request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey.Reveal())
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")

	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Only network errors are known not to quote the response.
		var network *net.OpError
		if errors.As(err, &network) {
			return fmt.Errorf("send message to Stavrobot: %w", network)
		}
		return errors.New("send message to Stavrobot: request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Stavrobot answered with status %d", response.StatusCode)
	}
	err = readReply(response.Body, emit)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

type chunk struct {
	Error   *struct{} `json:"error"`
	Choices []struct {
		// Only content is decoded, so reasoning and tool calls can never be
		// spoken.
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// readReply consumes a server-sent event stream. Comment lines, which Stavrobot
// sends as keepalives, and fields other than data are ignored.
func readReply(body io.Reader, emit func(text string) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, maximumLineBytes)
	var data []string
	finishReason := ""
	for scanner.Scan() {
		line := scanner.Text()
		if value, found := strings.CutPrefix(line, "data:"); found {
			data = append(data, strings.TrimPrefix(value, " "))
			continue
		}
		if line != "" || data == nil {
			continue
		}
		event := strings.Join(data, "\n")
		data = nil

		if event == "[DONE]" {
			if finishReason != "stop" {
				return errors.New("Stavrobot reply is incomplete")
			}
			return nil
		}
		var decoded chunk
		if err := json.Unmarshal([]byte(event), &decoded); err != nil {
			return errors.New("decode Stavrobot event: invalid JSON")
		}
		if decoded.Error != nil {
			return errors.New("Stavrobot reported an error")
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
	if err := scanner.Err(); err != nil {
		return errors.New("read Stavrobot reply: stream failed")
	}
	return fmt.Errorf("Stavrobot reply ended early: %w", io.ErrUnexpectedEOF)
}
