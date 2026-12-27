package stavrobot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"colloquy/internal/provider"
)

var (
	_ provider.SteeringResponder = (*Client)(nil)
	_ provider.Steering          = (*steeringSession)(nil)
	_ provider.RequestSteering   = (*steeringSession)(nil)
)

// OpenSteering returns a steering session.
func (c *Client) OpenSteering() provider.Steering {
	return &steeringSession{
		client:  c,
		ids:     map[string]uint32{},
		active:  map[uint32]string{},
		changed: make(chan struct{}),
	}
}

// steeringSession maps Stavrobot's completion identifiers to the controller's
// request identifiers. Streams arrive independently, so a steering marker can
// name a completion before that completion's first chunk is read.
type steeringSession struct {
	client *Client

	mu           sync.Mutex
	ids          map[string]uint32
	active       map[uint32]string
	waitingForID int
	changed      chan struct{}
}

func (s *steeringSession) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *steeringSession) assignID(request uint32, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, found := s.active[request]
	if !found {
		return errors.New("Stavrobot stream is no longer active")
	}
	if current != "" {
		if current != id {
			return errors.New("Stavrobot completion id changed")
		}
		return nil
	}
	if existing, found := s.ids[id]; found && existing != request {
		return errors.New("Stavrobot reused a completion id")
	}
	s.active[request] = id
	s.ids[id] = request
	s.waitingForID--
	s.broadcastLocked()
	return nil
}

func (s *steeringSession) resolveID(ctx context.Context, id string) (uint32, error) {
	for {
		s.mu.Lock()
		if request, found := s.ids[id]; found {
			s.mu.Unlock()
			return request, nil
		}
		if s.waitingForID == 0 {
			s.mu.Unlock()
			return 0, errors.New("Stavrobot steering target is unknown")
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// Respond implements provider.Steering.
func (s *steeringSession) Respond(ctx context.Context, request uint32, text string, emit func(provider.SteeringEvent) error) error {
	return s.RespondRequest(ctx, request, provider.Request{Text: text}, emit)
}

// RespondRequest implements provider.RequestSteering.
func (s *steeringSession) RespondRequest(ctx context.Context, request uint32, turn provider.Request, emit func(provider.SteeringEvent) error) error {
	s.mu.Lock()
	if _, found := s.active[request]; found {
		s.mu.Unlock()
		return errors.New("Stavrobot request is already active")
	}
	s.active[request] = ""
	s.waitingForID++
	s.broadcastLocked()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if current, found := s.active[request]; found {
			if current == "" {
				s.waitingForID--
			}
			delete(s.active, request)
		}
		s.broadcastLocked()
		s.mu.Unlock()
	}()

	response, err := s.client.sendCompletion(ctx, turn)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	err = s.readSteeringReply(ctx, request, response.Body, emit)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *steeringSession) readSteeringReply(ctx context.Context, request uint32, body io.Reader, emit func(provider.SteeringEvent) error) error {
	events := newSSEScanner(body)
	finishReason := ""
	id := ""
	started := false
	steeredAck := false
	target := request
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
			if steeredAck {
				if finishReason != "stop" {
					return errors.New("Stavrobot reply is incomplete")
				}
				return nil
			}
			calls, err := completedToolCalls(&toolCalls, finishReason)
			if err != nil {
				return err
			}
			if len(calls) > 0 {
				if err := emit(provider.SteeringEvent{Kind: provider.SteeringToolCalls, Request: target, ToolCalls: calls}); err != nil {
					return fmt.Errorf("deliver tool calls: %w", err)
				}
			}
			return nil
		}
		decoded, err := decodeStavrobotEvent(event)
		if err != nil {
			return err
		}
		if !started {
			if decoded.ID == "" {
				return errors.New("Stavrobot reply had no completion id")
			}
			id = decoded.ID
			if err := s.assignID(request, id); err != nil {
				return err
			}
			started = true
			if err := emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: request}); err != nil {
				return fmt.Errorf("deliver steering event: %w", err)
			}
		} else if decoded.ID != "" && decoded.ID != id {
			return errors.New("Stavrobot completion id changed")
		}

		if decoded.Stavrobot != nil {
			switch decoded.Stavrobot.Event {
			case "steering_applied":
				if decoded.Stavrobot.Request == "" {
					return errors.New("Stavrobot steering event had no target")
				}
				targetRequest, err := s.resolveID(ctx, decoded.Stavrobot.Request)
				if err != nil {
					return err
				}
				if targetRequest != target {
					toolCalls = toolCallAccumulator{}
				}
				target = targetRequest
				if err := emit(provider.SteeringEvent{Kind: provider.SteeringApplied, Request: request, Target: targetRequest}); err != nil {
					return fmt.Errorf("deliver steering event: %w", err)
				}
			case "steered":
				if decoded.Stavrobot.Into == "" {
					return errors.New("Stavrobot steered event had no target")
				}
				intoRequest, err := s.resolveID(ctx, decoded.Stavrobot.Into)
				if err != nil {
					return err
				}
				steeredAck = true
				if err := emit(provider.SteeringEvent{Kind: provider.SteeringSteered, Request: request, Target: intoRequest}); err != nil {
					return fmt.Errorf("deliver steering event: %w", err)
				}
			}
		} else if !steeredAck && len(decoded.Choices) > 0 {
			if err := toolCalls.add(decoded.Choices[0].Delta.ToolCalls); err != nil {
				return err
			}
			if content := decoded.Choices[0].Delta.Content; content != "" {
				if err := emit(provider.SteeringEvent{Kind: provider.SteeringDelta, Request: target, Text: content}); err != nil {
					return fmt.Errorf("deliver reply text: %w", err)
				}
			}
		}
		if finishReasonValue := decoded.finishReason(); finishReasonValue != "" {
			finishReason = finishReasonValue
		}
	}
}
