// Package provider defines the speech and agent services a session uses.
// docs/contracts.md describes their meaning.
package provider

import (
	"context"
	"errors"
)

// Recognizer turns speech into text.
type Recognizer interface {
	// Open starts a stream that lives until ctx is cancelled or Close is called.
	Open(ctx context.Context) (RecognitionStream, error)
}

// RecognitionStream accepts audio in the protocol's input format. One goroutine
// may call SendAudio while another calls Receive.
type RecognitionStream interface {
	SendAudio(ctx context.Context, pcm []byte) error
	// Receive blocks until the transcript changes or the stream fails.
	Receive(ctx context.Context) (Transcript, error)
	Close() error
}

// Transcript is the state of the current utterance. Both texts are cumulative
// for the utterance, not increments.
type Transcript struct {
	// Stable text will not change. It does not mean the user has finished.
	Stable string
	// Provisional text follows Stable and may still be revised.
	Provisional string
	// EndOfTurn says the user has finished: Stable is the complete turn,
	// Provisional is empty, and the next Transcript starts a new utterance.
	EndOfTurn bool
}

// Synthesizer turns one phrase into speech.
type Synthesizer interface {
	// Synthesize calls emit, in order, with chunks of audio in the protocol's
	// output format, each holding whole samples. It returns after the last
	// chunk, or with an error if emit fails or ctx is cancelled, and never
	// calls emit after returning. It is safe for concurrent use.
	Synthesize(ctx context.Context, text string, emit func(pcm []byte) error) error
}

// Responder sends one user message to the agent.
type Responder interface {
	// Respond submits message exactly once, without retrying. It calls emit with
	// increments of public assistant text only. It returns nil only when the reply
	// completed. After an error the message may or may not have been acted on, so
	// it must not be sent again. Cancelling ctx stops listening and does not
	// promise to stop the agent. It is safe for concurrent use.
	Respond(ctx context.Context, message string, emit func(text string) error) error
}

// SteeringEventKind tells the controller what a SteeringEvent reports.
type SteeringEventKind uint8

const (
	// SteeringStarted reports that the first chunk of a submission arrived.
	SteeringStarted SteeringEventKind = iota
	// SteeringDelta is public reply text for Request.
	SteeringDelta
	// SteeringApplied reports that Request's stream delivers Target's reply from
	// now on.
	SteeringApplied
	// SteeringSteered reports that Request was steered into Target's stream and
	// produces no reply text itself.
	SteeringSteered
	// SteeringStopped reports that Request's stream received the final stopped
	// event for a cancellation.
	SteeringStopped
)

// SteeringEvent is one thing a steering responder reports to the controller.
type SteeringEvent struct {
	Kind SteeringEventKind
	// Request is the submitting turn for Started, Applied, Steered and Stopped,
	// and the turn that receives Text for Delta.
	Request uint32
	// Target is the correction turn for Applied, or the stream's submitting turn
	// that receives the reply for Steered.
	Target uint32
	Text   string
	// Stoppable reports whether Started's stream advertised cancellation.
	Stoppable bool
}

// StopResult is how a responder answered a stop control request.
type StopResult uint8

const (
	StopStopped StopResult = iota
	StopIgnored
)

var (
	// ErrStopStale says the stop target is no longer active.
	ErrStopStale = errors.New("stop target is not active")
	// ErrStopUnsupported says the active stream did not advertise cancellation.
	ErrStopUnsupported = errors.New("stop is not supported by this stream")
)

// Steering is one session's view of a steerable responder. It maps the
// controller's turn identifiers to the responder's concurrent streams, so
// control requests and events cannot cross streams.
type Steering interface {
	// Respond submits message for request exactly once, without retrying. It may
	// be called concurrently for different requests. Events are in stream order.
	Respond(ctx context.Context, request uint32, message string, emit func(SteeringEvent) error) error
	// Stop requests cancellation of request's active stream. It returns
	// ErrStopStale or ErrStopUnsupported without sending a control request when
	// the target cannot be cancelled.
	Stop(ctx context.Context, request uint32) (StopResult, error)
}

// SteeringResponder is a Responder that can open a Steering session.
type SteeringResponder interface {
	// OpenSteering returns a session, or nil when steering is disabled.
	OpenSteering() Steering
}
