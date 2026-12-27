// Package provider defines the speech and agent services a session uses.
// docs/contracts.md describes their meaning.
package provider

import (
	"context"
	"encoding/json"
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

// PreparingSynthesizer is a Synthesizer that can open a connection while the
// reply text is still being generated.
type PreparingSynthesizer interface {
	// Prepare starts opening one connection in the background and returns a
	// one-use synthesizer for it. The connection belongs to the caller, not to
	// the shared Synthesizer.
	Prepare(ctx context.Context) PreparedSynthesizer
}

// PreparedSynthesizer is a one-use Synthesizer whose phrase reuses the
// connection that Prepare opened. If opening failed, Synthesize opens a
// connection the normal way.
type PreparedSynthesizer interface {
	Synthesizer
	// Close closes the connection if the prepared synthesizer was not used.
	Close()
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
	// SteeringToolCalls reports a complete batch of client tool calls for Request.
	SteeringToolCalls
)

// SteeringEvent is one thing a steering responder reports to the controller.
type SteeringEvent struct {
	Kind SteeringEventKind
	// Request is the submitting turn for Started, Applied and Steered, and the
	// turn that receives Text for Delta.
	Request uint32
	// Target is the correction turn for Applied, or the stream's submitting turn
	// that receives the reply for Steered.
	Target uint32
	Text   string
	// ToolCalls is the complete batch for SteeringToolCalls.
	ToolCalls []ToolCall
}

// Steering is one session's view of a steerable responder. It maps the
// controller's turn identifiers to the responder's concurrent streams, so
// events cannot cross streams.
type Steering interface {
	// Respond submits message for request exactly once, without retrying. It may
	// be called concurrently for different requests. Events are in stream order.
	Respond(ctx context.Context, request uint32, message string, emit func(SteeringEvent) error) error
}

// SteeringResponder is a Responder that can open a Steering session.
type SteeringResponder interface {
	// OpenSteering returns a session, or nil when steering is disabled.
	OpenSteering() Steering
}

// FunctionDefinition is the function member of an OpenAI function tool.
type FunctionDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolDefinition is one OpenAI function tool declared by the browser.
type ToolDefinition struct {
	Type     string             `json:"type"`
	Function FunctionDefinition `json:"function"`
}

// ToolCall is one tool call requested by the assistant.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolResult is the client's result for one tool call.
type ToolResult struct {
	ID      string `json:"id"`
	Content string `json:"content"`
}

// Request is one assistant turn. A normal turn carries Text; a tool continuation
// carries the assistant's ToolCalls and the client's ToolResults. Tools are the
// browser's declarations for the session and are sent on every request.
type Request struct {
	Text        string
	Tools       []ToolDefinition
	ToolCalls   []ToolCall
	ToolResults []ToolResult
}

// ResponseEvent is one increment from a tool-capable Responder. Text is public
// reply text; ToolCalls is a complete batch of client tool calls. They may be
// emitted separately, with any text before the calls.
type ResponseEvent struct {
	Text      string
	ToolCalls []ToolCall
}

// RequestResponder is a Responder that accepts session tools and tool results.
type RequestResponder interface {
	// RespondRequest submits request exactly once, without retrying. It calls
	// emit in stream order with reply text increments and any complete tool call
	// batch before returning. It returns nil only when the reply completed.
	RespondRequest(ctx context.Context, request Request, emit func(ResponseEvent) error) error
}

// RequestSteering is a Steering that accepts session tools and tool results.
type RequestSteering interface {
	// RespondRequest submits request for the controller's turn exactly once,
	// without retrying. Events are in stream order. SteeringToolCalls uses
	// Request for the turn that receives the calls.
	RespondRequest(ctx context.Context, request uint32, turn Request, emit func(SteeringEvent) error) error
}
