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
	"slices"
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

var (
	_ provider.Responder        = (*Client)(nil)
	_ provider.RequestResponder = (*Client)(nil)
)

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
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type completionRequest struct {
	Model    string                    `json:"model,omitempty"`
	Messages []message                 `json:"messages"`
	Tools    []provider.ToolDefinition `json:"tools,omitempty"`
	Stream   bool                      `json:"stream"`
}

// Respond implements provider.Responder. The session controller uses
// RespondRequest for Stavrobot, so this exists only to satisfy the older
// interface and forwards text only.
func (c *Client) Respond(ctx context.Context, text string, emit func(text string) error) error {
	return c.RespondRequest(ctx, provider.Request{Text: text}, func(event provider.ResponseEvent) error {
		if event.Text == "" {
			return nil
		}
		return emit(event.Text)
	})
}

// RespondRequest implements provider.RequestResponder.
func (c *Client) RespondRequest(ctx context.Context, request provider.Request, emit func(provider.ResponseEvent) error) error {
	response, err := c.sendCompletion(ctx, request)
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
		// Reasoning is not decoded, so it can never be spoken or forwarded.
		Delta struct {
			Role      string             `json:"role"`
			Content   string             `json:"content"`
			ToolCalls []streamedToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Stavrobot *struct {
		Event   string `json:"event"`
		Request string `json:"request"`
		Into    string `json:"into"`
	} `json:"stavrobot"`
}

type streamedToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type toolCallAccumulator struct {
	calls map[int]*provider.ToolCall
}

func (a *toolCallAccumulator) add(deltas []streamedToolCall) error {
	if len(deltas) == 0 {
		return nil
	}
	if a.calls == nil {
		a.calls = map[int]*provider.ToolCall{}
	}
	for _, delta := range deltas {
		if delta.Index < 0 {
			return errors.New("Stavrobot tool call index is invalid")
		}
		call := a.calls[delta.Index]
		if call == nil {
			call = &provider.ToolCall{}
			a.calls[delta.Index] = call
		}
		if delta.ID != "" {
			if call.ID != "" && call.ID != delta.ID {
				return errors.New("Stavrobot tool call id changed")
			}
			call.ID = delta.ID
		}
		if delta.Function.Name != "" {
			if call.Name != "" && call.Name != delta.Function.Name {
				return errors.New("Stavrobot tool call name changed")
			}
			call.Name = delta.Function.Name
		}
		call.Arguments += delta.Function.Arguments
	}
	return nil
}

func (a *toolCallAccumulator) complete() ([]provider.ToolCall, error) {
	if len(a.calls) == 0 {
		return nil, nil
	}
	indices := make([]int, 0, len(a.calls))
	for index := range a.calls {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	calls := make([]provider.ToolCall, 0, len(indices))
	seen := make(map[string]bool, len(indices))
	for _, index := range indices {
		call := *a.calls[index]
		if call.ID == "" || call.Name == "" {
			return nil, errors.New("Stavrobot tool call is incomplete")
		}
		if seen[call.ID] {
			return nil, errors.New("Stavrobot reused a tool call id")
		}
		seen[call.ID] = true
		calls = append(calls, call)
	}
	return calls, nil
}

func buildCompletionRequest(model string, request provider.Request) completionRequest {
	messages := make([]message, 0, len(request.ToolResults)+1)
	if len(request.ToolResults) > 0 {
		calls := make([]toolCall, 0, len(request.ToolCalls))
		for _, call := range request.ToolCalls {
			converted := toolCall{ID: call.ID, Type: "function"}
			converted.Function.Name = call.Name
			converted.Function.Arguments = call.Arguments
			calls = append(calls, converted)
		}
		messages = append(messages, message{Role: "assistant", ToolCalls: calls})
		for _, result := range request.ToolResults {
			content := result.Content
			messages = append(messages, message{Role: "tool", Content: &content, ToolCallID: result.ID})
		}
	} else {
		text := request.Text
		messages = append(messages, message{Role: "user", Content: &text})
	}
	return completionRequest{
		Model:    model,
		Messages: messages,
		Tools:    request.Tools,
		Stream:   true,
	}
}

func (c *Client) sendCompletion(ctx context.Context, turn provider.Request) (*http.Response, error) {
	body, err := json.Marshal(buildCompletionRequest(c.model, turn))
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
	request.Header.Set("X-Stavrobot-Steer", "true")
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

func completedToolCalls(accumulator *toolCallAccumulator, finishReason string) ([]provider.ToolCall, error) {
	if finishReason != "stop" && finishReason != "tool_calls" {
		return nil, errors.New("Stavrobot reply is incomplete")
	}
	if finishReason != "tool_calls" {
		return nil, nil
	}
	calls, err := accumulator.complete()
	if err != nil {
		return nil, err
	}
	if len(calls) == 0 {
		return nil, errors.New("Stavrobot reply had no tool calls")
	}
	return calls, nil
}

// readReply consumes a server-sent event stream. Comment lines, which Stavrobot
// sends as keepalives, and fields other than data are ignored.
func readReply(body io.Reader, emit func(provider.ResponseEvent) error) error {
	events := newSSEScanner(body)
	finishReason := ""
	var toolCalls toolCallAccumulator
	for {
		event, ok, err := events.next()
		if err != nil {
			return errors.New("read Stavrobot reply: stream failed")
		}
		if !ok {
			return fmt.Errorf("Stavrobot reply ended early: %w", io.ErrUnexpectedEOF)
		}
		if event == "[DONE]" {
			calls, err := completedToolCalls(&toolCalls, finishReason)
			if err != nil {
				return err
			}
			if len(calls) > 0 {
				if err := emit(provider.ResponseEvent{ToolCalls: calls}); err != nil {
					return fmt.Errorf("deliver tool calls: %w", err)
				}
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
		if err := toolCalls.add(choice.Delta.ToolCalls); err != nil {
			return err
		}
		if choice.Delta.Content != "" {
			if err := emit(provider.ResponseEvent{Text: choice.Delta.Content}); err != nil {
				return fmt.Errorf("deliver reply text: %w", err)
			}
		}
		if choice.FinishReason != "" {
			finishReason = choice.FinishReason
		}
	}
}
