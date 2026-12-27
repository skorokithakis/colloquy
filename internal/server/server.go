// Package server serves the embedded page and the browser WebSocket.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/config"
	"colloquy/internal/protocol"
)

const (
	maximumFrameBytes = 64 * 1024
	maximumLoginBytes = 4 * 1024
	// ReadTimeout bounds reading an HTTP request, including its body.
	ReadTimeout  = 5 * time.Second
	pingInterval = 15 * time.Second
)

// SessionFunc runs one browser session until it disconnects or ctx ends. It
// must release everything it started before returning.
type SessionFunc func(ctx context.Context, connection protocol.Connection) error

// New returns the handler for the application. origin is a validated
// scheme://host[:port]; token authenticates sessions when nonempty; only one
// session may be active at a time.
func New(origin string, token config.Secret, assets fs.FS, session SessionFunc) (http.Handler, error) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return nil, fmt.Errorf("parse origin: %w", err)
	}
	if err := config.ValidateToken(token); err != nil {
		return nil, err
	}
	auth := newAuthorization(origin, token, parsed.Scheme == "https")

	active := make(chan struct{}, 1)
	files := http.FileServerFS(assets)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(writer http.ResponseWriter, request *http.Request) {
		if auth.pageAllowed(request) {
			files.ServeHTTP(writer, request)
			return
		}
		serveLogin(writer, assets, http.StatusOK, false)
	})
	mux.Handle("GET /", files)
	mux.HandleFunc("POST /login", func(writer http.ResponseWriter, request *http.Request) {
		present, exact := auth.originExact(request)
		if !present || !exact {
			http.Error(writer, "forbidden origin", http.StatusForbidden)
			return
		}
		if auth.token == "" {
			http.Error(writer, "not found", http.StatusNotFound)
			return
		}
		request.Body = http.MaxBytesReader(writer, request.Body, maximumLoginBytes)
		if err := request.ParseForm(); err != nil {
			var netError net.Error
			if errors.As(err, &netError) && netError.Timeout() {
				http.Error(writer, "request timeout", http.StatusRequestTimeout)
				return
			}
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		if !constantTimeEqual(request.PostForm.Get("token"), auth.token) {
			serveLogin(writer, assets, http.StatusUnauthorized, true)
			return
		}
		auth.setSessionCookie(writer)
		http.Redirect(writer, request, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /session", func(writer http.ResponseWriter, request *http.Request) {
		switch auth.sessionStatus(request) {
		case http.StatusForbidden:
			http.Error(writer, "forbidden origin", http.StatusForbidden)
			return
		case http.StatusUnauthorized:
			writer.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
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
		// Bound request reads even when the caller's HTTP server has no read
		// timeout. WebSocket upgrades clear HTTP deadlines when they hijack.
		controller := http.NewResponseController(writer)
		if err := controller.SetReadDeadline(time.Now().Add(ReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			log.Printf("request deadline: %v", err)
			http.Error(writer, "server unavailable", http.StatusInternalServerError)
			return
		}
		// Without this, DNS rebinding lets another site reach a loopback server.
		if !strings.EqualFold(request.Host, parsed.Host) {
			http.Error(writer, "open "+origin+" instead", http.StatusMisdirectedRequest)
			return
		}
		header := writer.Header()
		header.Set("Content-Security-Policy", "default-src 'self'; form-action 'self'; frame-ancestors 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Cache-Control", "no-store")
		mux.ServeHTTP(writer, request)
	}), nil
}

func serveLogin(writer http.ResponseWriter, assets fs.FS, status int, incorrectToken bool) {
	content, err := fs.ReadFile(assets, "login.html")
	if err != nil {
		log.Printf("login page: %v", err)
		http.Error(writer, "login page unavailable", http.StatusInternalServerError)
		return
	}
	page, err := template.New("login").Parse(string(content))
	if err != nil {
		log.Printf("login page: %v", err)
		http.Error(writer, "login page unavailable", http.StatusInternalServerError)
		return
	}
	var body bytes.Buffer
	if err := page.Execute(&body, struct{ IncorrectToken bool }{incorrectToken}); err != nil {
		log.Printf("login page: %v", err)
		http.Error(writer, "login page unavailable", http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(status)
	writer.Write(body.Bytes())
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
