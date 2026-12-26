// Package server serves the embedded page and the browser WebSocket.
package server

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/protocol"
)

const (
	maximumFrameBytes = 64 * 1024
	pingInterval      = 15 * time.Second
)

// SessionFunc runs one browser session until it disconnects or ctx ends. It
// must release everything it started before returning.
type SessionFunc func(ctx context.Context, connection protocol.Connection) error

// New returns the handler for the application. origin is a validated
// scheme://host[:port]; only one session may be active at a time.
func New(origin string, assets fs.FS, session SessionFunc) (http.Handler, error) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return nil, fmt.Errorf("parse origin: %w", err)
	}

	active := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(assets))
	mux.HandleFunc("GET /session", func(writer http.ResponseWriter, request *http.Request) {
		// The library accepts requests without an Origin header, so compare it here.
		if request.Header.Get("Origin") != origin {
			http.Error(writer, "forbidden origin", http.StatusForbidden)
			return
		}
		socket, err := websocket.Accept(writer, request, nil)
		if err != nil {
			log.Printf("websocket handshake: %v", err)
			return
		}
		defer socket.CloseNow()

		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		default:
			// A browser cannot read a rejected handshake, but can read a close code.
			socket.Close(websocket.StatusTryAgainLater, "another session is active")
			return
		}
		serve(request.Context(), socket, session)
	})

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// Without this, DNS rebinding lets another site reach a loopback server.
		if !strings.EqualFold(request.Host, parsed.Host) {
			http.Error(writer, "open "+origin+" instead", http.StatusMisdirectedRequest)
			return
		}
		header := writer.Header()
		header.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Cache-Control", "no-store")
		mux.ServeHTTP(writer, request)
	}), nil
}

func serve(parent context.Context, socket *websocket.Conn, session SessionFunc) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	socket.SetReadLimit(maximumFrameBytes)

	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingContext, cancelPing := context.WithTimeout(ctx, pingInterval)
				err := socket.Ping(pingContext)
				cancelPing()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	peer := &connection{socket: socket}
	err := session(ctx, peer)
	// A write that is under way while the browser closes fails with an error
	// that lacks the close status, which only the read reports.
	if err != nil && websocket.CloseStatus(peer.readError) != -1 {
		err = peer.readError
	}
	switch status := websocket.CloseStatus(err); {
	case err == nil:
		socket.Close(websocket.StatusNormalClosure, "")
	case status == websocket.StatusNormalClosure || status == websocket.StatusGoingAway:
	default:
		log.Printf("session: %v", err)
		socket.Close(websocket.StatusInternalError, "session failed")
	}
}

type connection struct {
	socket *websocket.Conn
	// readError may be read once the session has returned.
	readError error
}

func (c *connection) Receive(ctx context.Context) (protocol.ClientMessage, error) {
	kind, frame, err := c.socket.Read(ctx)
	if err != nil {
		c.readError = err
		return nil, err
	}
	if kind == websocket.MessageBinary {
		if len(frame)%2 != 0 {
			return nil, fmt.Errorf("microphone frame has a partial sample")
		}
		return protocol.Microphone{PCM: frame}, nil
	}
	return protocol.DecodeClient(frame)
}

func (c *connection) Send(ctx context.Context, message protocol.ServerMessage) error {
	frame, err := protocol.EncodeServer(message)
	if err != nil {
		return err
	}
	return c.socket.Write(ctx, websocket.MessageText, frame)
}

func (c *connection) SendAudio(ctx context.Context, segment uint32, pcm []byte) error {
	return c.socket.Write(ctx, websocket.MessageBinary, protocol.EncodeAudio(segment, pcm))
}
