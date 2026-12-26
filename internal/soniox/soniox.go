// Package soniox implements speech recognition and synthesis with Soniox's
// WebSocket APIs.
//
// Protocol references:
// https://soniox.com/docs/api-reference/stt/websocket-api
// https://soniox.com/docs/api-reference/tts/websocket-api
package soniox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/config"
)

// Soniox audio messages are larger than the library's 32 KiB default limit.
const maximumMessageBytes = 4 << 20

// endpoint returns the WebSocket URL of a Soniox service. Only known regions are
// accepted, so that a setting cannot send the key to another host. See
// https://soniox.com/docs/data-residency
func endpoint(service, region, path string) (string, error) {
	switch region {
	case "":
		return "wss://" + service + ".soniox.com/" + path, nil
	case "eu", "jp", "in":
		return "wss://" + service + "." + region + ".soniox.com/" + path, nil
	}
	return "", errors.New("SONIOX_REGION must be eu, jp, in or empty for the US")
}

// providerError is the error part of a Soniox response. Only the number is
// decoded, because errors are logged and Soniox's text may quote the request.
type providerError struct {
	Code int `json:"error_code"`
}

func (e providerError) err() error {
	if e.Code == 0 {
		return nil
	}
	return fmt.Errorf("soniox error %d", e.Code)
}

// transportError keeps what is safe to log from a connection failure. Close
// reasons and handshake failures can quote the provider.
func transportError(action string, err error) error {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return fmt.Errorf("%s: %w", action, cause)
		}
	}
	if status := websocket.CloseStatus(err); status != -1 {
		return fmt.Errorf("%s: closed with status %d", action, status)
	}
	return fmt.Errorf("%s: connection failed", action)
}

func dial(ctx context.Context, url string, apiKey config.Secret) (*websocket.Conn, error) {
	socket, response, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + apiKey.Reveal()}},
	})
	if err != nil {
		if response != nil {
			return nil, fmt.Errorf("connect to soniox: status %d", response.StatusCode)
		}
		return nil, transportError("connect to soniox", err)
	}
	socket.SetReadLimit(maximumMessageBytes)
	return socket, nil
}

func writeJSON(ctx context.Context, socket *websocket.Conn, message any) error {
	frame, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode soniox message: %w", err)
	}
	if err := socket.Write(ctx, websocket.MessageText, frame); err != nil {
		return transportError("send to soniox", err)
	}
	return nil
}

// readJSON fails if Soniox stays silent for timeout, which is how a connection
// lost without a close frame shows up.
func readJSON(ctx context.Context, socket *websocket.Conn, timeout time.Duration, message any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, frame, err := socket.Read(ctx)
	if err != nil {
		return transportError("receive from soniox", err)
	}
	if err := json.Unmarshal(frame, message); err != nil {
		return errors.New("decode soniox message: invalid response")
	}
	return nil
}
