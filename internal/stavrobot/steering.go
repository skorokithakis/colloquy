package stavrobot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"colloquy/internal/provider"
)

var (
	_ provider.SteeringResponder = (*Client)(nil)
	_ provider.Steering          = (*steeringSession)(nil)
)

// OpenSteering returns a steering session, or nil when steering is disabled.
func (c *Client) OpenSteering() provider.Steering {
	if !c.steer {
		return nil
	}
	return &steeringSession{
		client:  c,
		ids:     map[string]uint32{},
		active:  map[uint32]*activeStream{},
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
	active       map[uint32]*activeStream
	waitingForID int
	changed      chan struct{}
}

type activeStream struct {
	id        string
	stoppable bool
}

func (s *steeringSession) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *steeringSession) assignID(request uint32, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.active[request]
	if state == nil {
		return errors.New("Stavrobot stream is no longer active")
	}
	if state.id != "" {
		if state.id != id {
			return errors.New("Stavrobot completion id changed")
		}
		return nil
	}
	if existing, found := s.ids[id]; found && existing != request {
		return errors.New("Stavrobot reused a completion id")
	}
	state.id = id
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
	s.mu.Lock()
	if _, found := s.active[request]; found {
		s.mu.Unlock()
		return errors.New("Stavrobot request is already active")
	}
	s.active[request] = &activeStream{}
	s.waitingForID++
	s.broadcastLocked()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if state := s.active[request]; state != nil {
			if state.id == "" {
				s.waitingForID--
			}
			delete(s.active, request)
		}
		s.broadcastLocked()
		s.mu.Unlock()
	}()

	response, err := s.client.sendCompletion(ctx, text, true, "")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	stoppable := strings.EqualFold(strings.TrimSpace(response.Header.Get("X-Stavrobot-Stop")), "true")
	s.mu.Lock()
	if state := s.active[request]; state != nil {
		state.stoppable = stoppable
	}
	s.mu.Unlock()
	err = s.readSteeringReply(ctx, request, stoppable, response.Body, emit)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *steeringSession) readSteeringReply(ctx context.Context, request uint32, stoppable bool, body io.Reader, emit func(provider.SteeringEvent) error) error {
	events := newSSEScanner(body)
	finishReason := ""
	id := ""
	started := false
	steeredAck := false
	stopped := false
	target := request

	for {
		event, ok, err := events.next()
		if err != nil {
			if stopped {
				return nil
			}
			return errors.New("read Stavrobot reply: stream failed")
		}
		if !ok {
			if stopped {
				return nil
			}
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
		if !started {
			if decoded.ID == "" {
				return errors.New("Stavrobot reply had no completion id")
			}
			id = decoded.ID
			if err := s.assignID(request, id); err != nil {
				return err
			}
			started = true
			if err := emit(provider.SteeringEvent{Kind: provider.SteeringStarted, Request: request, Stoppable: stoppable}); err != nil {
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
			case "stopped":
				if !stopped {
					stopped = true
					if err := emit(provider.SteeringEvent{Kind: provider.SteeringStopped, Request: request}); err != nil {
						return fmt.Errorf("deliver steering event: %w", err)
					}
				}
			}
		} else if !steeredAck && !stopped && len(decoded.Choices) > 0 {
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

// Stop implements provider.Steering. It only sends a control request when the
// mapped active stream advertised the capability.
func (s *steeringSession) Stop(ctx context.Context, request uint32) (provider.StopResult, error) {
	s.mu.Lock()
	state := s.active[request]
	if state == nil || state.id == "" {
		s.mu.Unlock()
		return 0, provider.ErrStopStale
	}
	if !state.stoppable {
		s.mu.Unlock()
		return 0, provider.ErrStopUnsupported
	}
	target := state.id
	s.mu.Unlock()
	return s.client.stop(ctx, target)
}

func (c *Client) stop(ctx context.Context, target string) (provider.StopResult, error) {
	stopContext, cancel := context.WithTimeout(ctx, c.stopBodyTimeout)
	defer cancel()
	response, err := c.sendCompletion(stopContext, "/stop", true, target)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if stopContext.Err() != nil {
			return 0, errors.New("Stavrobot stop control timed out")
		}
		return 0, err
	}
	defer response.Body.Close()
	result, err := readStopReply(response.Body)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if stopContext.Err() != nil {
			return 0, errors.New("Stavrobot stop control timed out")
		}
		return 0, err
	}
	return result, nil
}

func readStopReply(body io.Reader) (provider.StopResult, error) {
	events := newSSEScanner(body)
	finishReason := ""
	seen := false
	result := provider.StopIgnored
	for {
		event, ok, err := events.next()
		if err != nil {
			return 0, errors.New("read Stavrobot stop reply: stream failed")
		}
		if !ok {
			return 0, fmt.Errorf("Stavrobot stop reply ended early: %w", io.ErrUnexpectedEOF)
		}
		if event == "[DONE]" {
			if finishReason != "stop" {
				return 0, errors.New("Stavrobot stop reply is incomplete")
			}
			if !seen {
				return 0, errors.New("Stavrobot stop reply had no result")
			}
			return result, nil
		}
		decoded, err := decodeStavrobotEvent(event)
		if err != nil {
			return 0, err
		}
		if decoded.Stavrobot != nil {
			switch decoded.Stavrobot.Event {
			case "stopped":
				if seen {
					return 0, errors.New("Stavrobot stop reply repeated its result")
				}
				seen, result = true, provider.StopStopped
			case "stop_ignored":
				if seen {
					return 0, errors.New("Stavrobot stop reply repeated its result")
				}
				seen, result = true, provider.StopIgnored
			}
		}
		if finishReasonValue := decoded.finishReason(); finishReasonValue != "" {
			finishReason = finishReasonValue
		}
	}
}
