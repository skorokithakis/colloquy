// Package protocol defines the messages between the browser and the server.
// docs/contracts.md describes their meaning and ordering.
package protocol

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"colloquy/internal/provider"
)

const (
	// InputSampleRate is the rate of microphone audio, in mono signed 16-bit
	// little-endian PCM.
	InputSampleRate = 16000
	// OutputSampleRate is the rate of synthesized audio, in the same encoding.
	OutputSampleRate = 24000
)

// Connection is one browser session. Receive must be called from a single
// goroutine, and must keep being called for keepalives to work. The send
// methods are safe for concurrent use.
type Connection interface {
	Receive(ctx context.Context) (ClientMessage, error)
	Send(ctx context.Context, message ServerMessage) error
	SendAudio(ctx context.Context, segment uint32, pcm []byte) error
}

// ClientMessage is Microphone, TextInput, SpeechStarted, SpeechEnded,
// PlaybackProgress, ToolsDeclare or ToolResults.
type ClientMessage interface{ clientMessage() }

// Microphone is a binary frame of input audio.
type Microphone struct{ PCM []byte }

// TextInput is a typed message.
type TextInput struct {
	Text string `json:"text"`
}

// SpeechStarted reports that the browser detected speech and paused playback.
type SpeechStarted struct{}

// SpeechEnded reports that the browser's speech detector went quiet.
type SpeechEnded struct{}

// PlaybackProgress reports how much of a segment has been heard.
type PlaybackProgress struct {
	Segment            uint32 `json:"segment"`
	PlayedMilliseconds int64  `json:"playedMilliseconds"`
	Finished           bool   `json:"finished"`
}

// ToolsDeclare declares the OpenAI function tools the client offers this session.
type ToolsDeclare struct {
	Tools []provider.ToolDefinition `json:"tools"`
}

// ToolResult is one client tool result in a ToolResults batch.
type ToolResult = provider.ToolResult

// ToolResults answers a batch of pending tool calls. Malformed reports a JSON
// shape problem that the session rejects recoverably instead of ending the
// connection.
type ToolResults struct {
	Results   []ToolResult `json:"results"`
	Malformed bool         `json:"-"`
}

func (Microphone) clientMessage()       {}
func (TextInput) clientMessage()        {}
func (SpeechStarted) clientMessage()    {}
func (SpeechEnded) clientMessage()      {}
func (PlaybackProgress) clientMessage() {}
func (ToolsDeclare) clientMessage()     {}
func (ToolResults) clientMessage()      {}

// DecodeClient parses a text frame from the browser.
func DecodeClient(frame []byte) (ClientMessage, error) {
	var envelope struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		return nil, fmt.Errorf("decode message: %w", err)
	}
	switch envelope.Type {
	case "input.text":
		return decode[TextInput](envelope.Data)
	case "speech.started":
		return SpeechStarted{}, nil
	case "speech.ended":
		return SpeechEnded{}, nil
	case "playback.progress":
		return decode[PlaybackProgress](envelope.Data)
	case "tools.declare":
		return decode[ToolsDeclare](envelope.Data)
	case "tool.results":
		return decodeToolResults(envelope.Data), nil
	}
	return nil, fmt.Errorf("unknown message type %q", envelope.Type)
}

// decodeToolResults decodes every JSON shape problem inside a tool results
// batch into Malformed so the session can reject it and keep the connection.
func decodeToolResults(data []byte) ToolResults {
	malformed := ToolResults{Malformed: true}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return malformed
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return malformed
	}
	rawResults, found := fields["results"]
	if !found {
		return malformed
	}
	var items []json.RawMessage
	if err := json.Unmarshal(rawResults, &items); err != nil || items == nil {
		return malformed
	}
	results := make([]ToolResult, 0, len(items))
	for _, item := range items {
		trimmedItem := bytes.TrimSpace(item)
		if len(trimmedItem) == 0 || trimmedItem[0] != '{' {
			return malformed
		}
		var resultFields map[string]json.RawMessage
		if err := json.Unmarshal(trimmedItem, &resultFields); err != nil || resultFields == nil {
			return malformed
		}
		rawID, found := resultFields["id"]
		if !found {
			return malformed
		}
		var id *string
		if err := json.Unmarshal(rawID, &id); err != nil || id == nil {
			return malformed
		}
		rawContent, found := resultFields["content"]
		if !found {
			return malformed
		}
		var content *string
		if err := json.Unmarshal(rawContent, &content); err != nil || content == nil {
			return malformed
		}
		results = append(results, ToolResult{ID: *id, Content: *content})
	}
	return ToolResults{Results: results}
}

func decode[T ClientMessage](data []byte) (ClientMessage, error) {
	var message T
	if err := json.Unmarshal(data, &message); err != nil {
		return nil, fmt.Errorf("decode %T: %w", message, err)
	}
	return message, nil
}

// ServerMessage is one of the message types below.
type ServerMessage interface{ serverType() string }

// Ready says the session was accepted and input may be sent.
type Ready struct{}

// Transcript is the whole of the utterance in progress; each one replaces the
// previous one.
type Transcript struct {
	Stable      string `json:"stable"`
	Provisional string `json:"provisional"`
}

// Source says how a turn was entered.
type Source string

// The sources of a turn.
const (
	Speech Source = "speech"
	Typed  Source = "typed"
	Tool   Source = "tool"
)

// TurnSubmitted marks a finished user turn that was sent to the agent.
type TurnSubmitted struct {
	Turn   uint32 `json:"turn"`
	Text   string `json:"text"`
	Source Source `json:"source"`
}

// ReplyDelta appends public assistant text to the reply for a turn.
type ReplyDelta struct {
	Turn uint32 `json:"turn"`
	Text string `json:"text"`
}

// ToolCall is one assistant tool call sent to the client.
type ToolCall = provider.ToolCall

// ToolCalls asks the client to run a batch of tool calls for a turn. It is sent
// before ReplyEnd.
type ToolCalls struct {
	Turn  uint32     `json:"turn"`
	Calls []ToolCall `json:"calls"`
}

// ReplyEnd says no more text will arrive for a turn.
type ReplyEnd struct {
	Turn uint32 `json:"turn"`
}

// ReplySpoken says all audio for a turn has finished or been discarded. It
// follows ReplyEnd for the same turn.
type ReplySpoken struct {
	Turn uint32 `json:"turn"`
}

// SegmentStart introduces the audio of one phrase of a reply.
type SegmentStart struct {
	Turn    uint32 `json:"turn"`
	Segment uint32 `json:"segment"`
	Text    string `json:"text"`
}

// SegmentEnd says all audio for a segment has been sent.
type SegmentEnd struct {
	Segment uint32 `json:"segment"`
}

// PlaybackResume answers one SpeechStarted, ending the pause it caused.
type PlaybackResume struct{}

// PlaybackCancel tells the browser to discard every segment up to and
// including ThroughSegment, queued, playing or still in flight.
type PlaybackCancel struct {
	ThroughSegment uint32 `json:"throughSegment"`
}

// Component names the part of the system that failed.
type Component string

// The components that can fail.
const (
	Recognizer  Component = "recognizer"
	Synthesizer Component = "synthesizer"
	Responder   Component = "responder"
	Session     Component = "session"
)

// Failure is an error to show to the user. Message must not contain
// credentials or raw provider responses.
type Failure struct {
	Component Component `json:"component"`
	Message   string    `json:"message"`
}

func (Ready) serverType() string          { return "session.ready" }
func (Transcript) serverType() string     { return "transcript" }
func (TurnSubmitted) serverType() string  { return "turn.submitted" }
func (ReplyDelta) serverType() string     { return "reply.delta" }
func (ToolCalls) serverType() string      { return "tool.calls" }
func (ReplyEnd) serverType() string       { return "reply.end" }
func (ReplySpoken) serverType() string    { return "reply.spoken" }
func (SegmentStart) serverType() string   { return "segment.start" }
func (SegmentEnd) serverType() string     { return "segment.end" }
func (PlaybackResume) serverType() string { return "playback.resume" }
func (PlaybackCancel) serverType() string { return "playback.cancel" }
func (Failure) serverType() string        { return "error" }

// EncodeServer builds a text frame for the browser.
func EncodeServer(message ServerMessage) ([]byte, error) {
	return json.Marshal(struct {
		Type string        `json:"type"`
		Data ServerMessage `json:"data"`
	}{message.serverType(), message})
}

// EncodeAudio builds a binary frame: the segment identifier as a big-endian
// uint32, followed by the PCM samples.
func EncodeAudio(segment uint32, pcm []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, segment), pcm...)
}
