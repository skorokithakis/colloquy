package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/config"
	"colloquy/internal/protocol"
)

var testAssets = fstest.MapFS{
	"index.html": {Data: []byte("page")},
	"login.html": {Data: []byte(`{{if .IncorrectToken}}<p role="alert">Incorrect token.</p>{{end}}<form method="post" action="/login">`)},
}

func startWithToken(t *testing.T, token config.Secret, session SessionFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	handler, err := New("http://"+server.Listener.Addr().String(), token, testAssets, session)
	if err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = handler
	server.Config.ReadTimeout = ReadTimeout
	server.Config.ReadHeaderTimeout = ReadTimeout
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func start(t *testing.T, session SessionFunc) *httptest.Server {
	t.Helper()
	return startWithToken(t, "", session)
}

func dial(ctx context.Context, server *httptest.Server, origin string) (*websocket.Conn, *http.Response, error) {
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	return websocket.Dial(ctx, server.URL+"/session", &websocket.DialOptions{HTTPHeader: header})
}

func TestRejectsForeignRequests(t *testing.T) {
	server := start(t, func(context.Context, protocol.Connection) error {
		t.Error("session started")
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, origin := range []string{"", "http://evil.example", strings.Replace(server.URL, "http:", "https:", 1)} {
		_, response, err := dial(ctx, server, origin)
		if err == nil || response.StatusCode != http.StatusForbidden {
			t.Errorf("origin %q was not forbidden: %v", origin, err)
		}
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "rebound.example"
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("foreign host got %d", response.StatusCode)
	}
}

func TestSingleSessionRoundTrip(t *testing.T) {
	server := start(t, func(ctx context.Context, connection protocol.Connection) error {
		if err := connection.Send(ctx, protocol.Ready{}); err != nil {
			return err
		}
		for {
			message, err := connection.Receive(ctx)
			if err != nil {
				return err
			}
			switch message := message.(type) {
			case protocol.TextInput:
				err = connection.Send(ctx, protocol.ReplyDelta{Turn: 1, Text: message.Text})
			case protocol.Microphone:
				err = connection.SendAudio(ctx, 258, message.PCM)
			}
			if err != nil {
				return err
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	read := func(socket *websocket.Conn) string {
		t.Helper()
		_, frame, err := socket.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return string(frame)
	}
	connect := func() *websocket.Conn {
		t.Helper()
		socket, _, err := dial(ctx, server, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { socket.CloseNow() })
		return socket
	}

	first := connect()
	if got := read(first); got != `{"type":"session.ready","data":{}}` {
		t.Fatalf("ready = %s", got)
	}

	second := connect()
	_, _, err := second.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
		t.Fatalf("second session: %v", err)
	}

	if err := first.Write(ctx, websocket.MessageText, []byte(`{"type":"input.text","data":{"text":"γεια"}}`)); err != nil {
		t.Fatal(err)
	}
	if got := read(first); got != `{"type":"reply.delta","data":{"turn":1,"text":"γεια"}}` {
		t.Fatalf("reply = %s", got)
	}
	if err := first.Write(ctx, websocket.MessageBinary, []byte{7, 8}); err != nil {
		t.Fatal(err)
	}
	if got := read(first); got != "\x00\x00\x01\x02\x07\x08" {
		t.Fatalf("audio = %q", got)
	}

	if err := first.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	// The slot is released shortly after the close handshake, so retry until then.
	for {
		_, _, err := connect().Read(ctx)
		if err == nil {
			return
		}
		if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
			t.Fatalf("after release: %v", err)
		}
	}
}

// A browser that closes while the server is writing must not be logged as a
// failure, although the write's error is what ends the session.
func TestCloseDuringWriteIsNotAFailure(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	server := start(t, func(ctx context.Context, connection protocol.Connection) error {
		if err := connection.Send(ctx, protocol.Ready{}); err != nil {
			return err
		}
		if _, err := connection.Receive(ctx); err == nil {
			t.Error("expected the close")
		}
		return errors.New("write failed")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A session is accepted only once the one before it has been logged.
	accepted := func() *websocket.Conn {
		t.Helper()
		for {
			socket, _, err := dial(ctx, server, server.URL)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { socket.CloseNow() })
			_, _, err = socket.Read(ctx)
			if err == nil {
				return socket
			}
			if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
				t.Fatal(err)
			}
		}
	}
	if err := accepted().Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	accepted()
	log.SetOutput(os.Stderr)
	// Sessions left over from earlier tests may log here too.
	if strings.Contains(logged.String(), "write failed") {
		t.Errorf("logged %q", logged.String())
	}
}

const testToken = "0123456789abcdef0123456789abcdef"

func TestNewRejectsShortToken(t *testing.T) {
	_, err := New("http://127.0.0.1:8737", config.Secret("too-short"), testAssets, func(context.Context, protocol.Connection) error {
		t.Error("session started")
		return nil
	})
	if err == nil {
		t.Fatal("short token was accepted")
	}
}

func TestSessionAuthenticationMatrix(t *testing.T) {
	server := startWithToken(t, testToken, func(context.Context, protocol.Connection) error {
		t.Error("rejected request started a session")
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cases := []struct {
		name, origin, authorization, cookie string
		want                                int
	}{
		{"no credentials", "", "", "", http.StatusUnauthorized},
		{"no credentials exact origin", server.URL, "", "", http.StatusUnauthorized},
		{"invalid bearer", "", "Bearer wrong-token", "", http.StatusUnauthorized},
		{"invalid bearer exact origin", server.URL, "Bearer wrong-token", "", http.StatusUnauthorized},
		{"malformed bearer", "", "Basic " + testToken, "", http.StatusUnauthorized},
		{"valid bearer wrong origin", "http://evil.example", "Bearer " + testToken, "", http.StatusForbidden},
		{"valid bearer other scheme", strings.Replace(server.URL, "http:", "https:", 1), "Bearer " + testToken, "", http.StatusForbidden},
		{"invalid cookie exact origin", server.URL, "", "colloquy_session=wrong", http.StatusUnauthorized},
		{"invalid cookie no origin", "", "", "colloquy_session=wrong", http.StatusUnauthorized},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			header := http.Header{}
			if test.origin != "" {
				header.Set("Origin", test.origin)
			}
			if test.authorization != "" {
				header.Set("Authorization", test.authorization)
			}
			if test.cookie != "" {
				header.Set("Cookie", test.cookie)
			}
			_, response, err := websocket.Dial(ctx, server.URL+"/session", &websocket.DialOptions{HTTPHeader: header})
			if err == nil || response == nil || response.StatusCode != test.want {
				t.Fatalf("dial = %v, response %v, want %d", err, response, test.want)
			}
		})
	}
}

func TestBearerAcceptsWithoutOrigin(t *testing.T) {
	for _, origin := range []string{"", "exact"} {
		t.Run("origin "+origin, func(t *testing.T) {
			server := startWithToken(t, testToken, func(ctx context.Context, connection protocol.Connection) error {
				if err := connection.Send(ctx, protocol.Ready{}); err != nil {
					return err
				}
				for {
					if _, err := connection.Receive(ctx); err != nil {
						return err
					}
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			header := http.Header{"Authorization": {"Bearer " + testToken}}
			if origin == "exact" {
				header.Set("Origin", server.URL)
			}
			socket, response, err := websocket.Dial(ctx, server.URL+"/session", &websocket.DialOptions{HTTPHeader: header})
			if err != nil {
				t.Fatalf("dial = %v, response %v", err, response)
			}
			t.Cleanup(func() { socket.CloseNow() })
			_, frame, err := socket.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if string(frame) != `{"type":"session.ready","data":{}}` {
				t.Fatalf("ready = %s", frame)
			}
		})
	}
}

func TestLoginAndCookieSession(t *testing.T) {
	server := startWithToken(t, testToken, func(ctx context.Context, connection protocol.Connection) error {
		if err := connection.Send(ctx, protocol.Ready{}); err != nil {
			return err
		}
		for {
			if _, err := connection.Receive(ctx); err != nil {
				return err
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	login := func(origin, token string) (*http.Response, error) {
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		body := url.Values{"token": {token}}.Encode()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/login", strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		return client.Do(request)
	}

	for _, test := range []struct {
		name, origin, token string
		want                int
	}{
		{"missing origin", "", testToken, http.StatusForbidden},
		{"wrong origin", "http://evil.example", testToken, http.StatusForbidden},
		{"wrong token", server.URL, "wrong-token", http.StatusUnauthorized},
		{"correct token", server.URL, testToken, http.StatusSeeOther},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, err := login(test.origin, test.token)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != test.want {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.want)
			}
			cookies := response.Cookies()
			if test.want != http.StatusSeeOther {
				if len(cookies) != 0 {
					t.Fatalf("rejected login set cookies: %v", cookies)
				}
				if test.want == http.StatusUnauthorized {
					body, err := io.ReadAll(response.Body)
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(string(body), `role="alert"`) || !strings.Contains(string(body), "Incorrect token.") {
						t.Fatalf("failed login feedback missing: %s", body)
					}
				}
				return
			}
			if response.Header.Get("Location") != "/" {
				t.Fatalf("location = %q", response.Header.Get("Location"))
			}
			if len(cookies) != 1 {
				t.Fatalf("cookies = %v", cookies)
			}
			cookie := cookies[0]
			if cookie.Name == "" || cookie.Value == "" || cookie.Value == testToken {
				t.Fatalf("cookie = %+v", cookie)
			}
			if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Secure || cookie.Path != "/" {
				t.Fatalf("cookie attributes = %+v", cookie)
			}
			if strings.Contains(response.Header.Get("Location"), testToken) {
				t.Fatal("token in redirect location")
			}
		})
	}

	response, err := login(server.URL, testToken)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	cookie := response.Cookies()[0]

	cookieHeader := cookie.Name + "=" + cookie.Value
	for _, test := range []struct {
		name, origin, cookie string
		want                 int
	}{
		{"cookie exact origin", server.URL, cookieHeader, 0},
		{"cookie without origin", "", cookieHeader, http.StatusForbidden},
		{"cookie wrong origin", "http://evil.example", cookieHeader, http.StatusForbidden},
		{"invalid cookie", server.URL, "colloquy_session=wrong", http.StatusUnauthorized},
	} {
		t.Run(test.name, func(t *testing.T) {
			header := http.Header{}
			if test.origin != "" {
				header.Set("Origin", test.origin)
			}
			if test.cookie != "" {
				header.Set("Cookie", test.cookie)
			}
			socket, response, err := websocket.Dial(ctx, server.URL+"/session", &websocket.DialOptions{HTTPHeader: header})
			if test.want == 0 {
				if err != nil {
					t.Fatalf("dial = %v, response %v", err, response)
				}
				t.Cleanup(func() { socket.CloseNow() })
				if _, frame, err := socket.Read(ctx); err != nil || string(frame) != `{"type":"session.ready","data":{}}` {
					t.Fatalf("ready = %s, %v", frame, err)
				}
				return
			}
			if err == nil || response == nil || response.StatusCode != test.want {
				t.Fatalf("dial = %v, response %v, want %d", err, response, test.want)
			}
		})
	}
}

func TestLoginCookieSecureOnHTTPS(t *testing.T) {
	origin := "https://talk.example"
	handler, err := New(origin, testToken, testAssets, func(context.Context, protocol.Connection) error {
		t.Error("session started")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, origin+"/login", strings.NewReader(url.Values{"token": {testToken}}.Encode()))
	request.Host = "talk.example"
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", origin)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("status = %d", recorder.Code)
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookies = %+v", cookies)
	}
	if strings.Contains(recorder.Body.String(), testToken) || strings.Contains(recorder.Header().Get("Location"), testToken) {
		t.Fatal("token leaked in login response")
	}
}

func TestLoginWithoutTokenIsNotFound(t *testing.T) {
	handler, err := New("http://127.0.0.1:8737", "", testAssets, func(context.Context, protocol.Connection) error {
		t.Error("session started")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8737/login", strings.NewReader("token=anything"))
	request.Host = "127.0.0.1:8737"
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "http://127.0.0.1:8737")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d", recorder.Code)
	}
}

func TestPageShowsTokenFormUntilAuthenticated(t *testing.T) {
	handler, err := New("http://127.0.0.1:8737", testToken, testAssets, func(context.Context, protocol.Connection) error {
		t.Error("session started")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request := func(cookie string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8737/", nil)
		req.Host = "127.0.0.1:8737"
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if body := request("").Body.String(); body != `<form method="post" action="/login">` {
		t.Fatalf("unauthenticated page = %q", body)
	}
	if body := request("colloquy_session=wrong").Body.String(); body != `<form method="post" action="/login">` {
		t.Fatalf("invalid cookie page = %q", body)
	}
	login := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8737/login", strings.NewReader(url.Values{"token": {testToken}}.Encode()))
	login.Host = "127.0.0.1:8737"
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	login.Header.Set("Origin", "http://127.0.0.1:8737")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, login)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login status = %d", rec.Code)
	}
	cookie := rec.Result().Cookies()[0]
	if body := request(cookie.Name + "=" + cookie.Value).Body.String(); body != "page" {
		t.Fatalf("authenticated page = %q", body)
	}
}

func TestIncompleteRequestsCannotHangShutdown(t *testing.T) {
	cases := []struct {
		name, token, method, path, origin, contentType, body string
	}{
		{"rejected origin", testToken, "POST", "/login", "http://evil.example", "application/x-www-form-urlencoded", "wrong"},
		{"disabled login", "", "POST", "/login", "exact", "application/x-www-form-urlencoded", "token=anything"},
		{"unsupported content type", testToken, "POST", "/login", "exact", "application/json", `{"token":"x"}`},
		{"unread page body", testToken, "GET", "/", "", "", "partial"},
	}
	var servers []*http.Server
	var names []string
	for _, test := range cases {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		origin := "http://" + listener.Addr().String()
		handler, err := New(origin, config.Secret(test.token), testAssets, func(context.Context, protocol.Connection) error {
			t.Error("session started")
			return nil
		})
		if err != nil {
			listener.Close()
			t.Fatal(err)
		}
		active := make(chan struct{})
		var once sync.Once
		httpServer := &http.Server{
			Handler:           handler,
			ReadTimeout:       ReadTimeout,
			ReadHeaderTimeout: ReadTimeout,
			ConnState: func(_ net.Conn, state http.ConnState) {
				if state == http.StateActive {
					once.Do(func() { close(active) })
				}
			},
		}
		served := make(chan error, 1)
		go func() { served <- httpServer.Serve(listener) }()
		t.Cleanup(func() {
			httpServer.Close()
			<-served
		})

		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		request := test.method + " " + test.path + " HTTP/1.1\r\nHost: " + listener.Addr().String() + "\r\n"
		requestOrigin := test.origin
		if requestOrigin == "exact" {
			requestOrigin = origin
		}
		if requestOrigin != "" {
			request += "Origin: " + requestOrigin + "\r\n"
		}
		if test.contentType != "" {
			request += "Content-Type: " + test.contentType + "\r\n"
		}
		request += "Content-Length: 100\r\n\r\n" + test.body
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatal(err)
		}
		select {
		case <-active:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s request did not become active", test.name)
		}
		servers = append(servers, httpServer)
		names = append(names, test.name)
	}

	shutdown := make([]chan error, len(servers))
	for index, httpServer := range servers {
		shutdown[index] = make(chan error, 1)
		go func(httpServer *http.Server, done chan error) {
			done <- httpServer.Shutdown(context.Background())
		}(httpServer, shutdown[index])
	}
	timer := time.NewTimer(ReadTimeout + 2*time.Second)
	defer timer.Stop()
	for index, done := range shutdown {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", names[index], err)
			}
		case <-timer.C:
			t.Fatalf("shutdown waited for %s", names[index])
		}
	}
}

func TestTokenRotationInvalidatesCookie(t *testing.T) {
	first := startWithToken(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", func(ctx context.Context, connection protocol.Connection) error {
		if err := connection.Send(ctx, protocol.Ready{}); err != nil {
			return err
		}
		for {
			if _, err := connection.Receive(ctx); err != nil {
				return err
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	login := func(server *httptest.Server, token string) *http.Cookie {
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		body := url.Values{"token": {token}}.Encode()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/login", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", server.URL)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusSeeOther {
			t.Fatalf("login status = %d", response.StatusCode)
		}
		return response.Cookies()[0]
	}
	oldCookie := login(first, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	rotatedToken := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	second := startWithToken(t, config.Secret(rotatedToken), func(ctx context.Context, connection protocol.Connection) error {
		if err := connection.Send(ctx, protocol.Ready{}); err != nil {
			return err
		}
		for {
			if _, err := connection.Receive(ctx); err != nil {
				return err
			}
		}
	})
	header := http.Header{"Origin": {second.URL}, "Cookie": {oldCookie.Name + "=" + oldCookie.Value}}
	_, response, err := websocket.Dial(ctx, second.URL+"/session", &websocket.DialOptions{HTTPHeader: header})
	if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old cookie dial = %v, response %v", err, response)
	}
	newCookie := login(second, rotatedToken)
	if newCookie.Value == oldCookie.Value {
		t.Fatal("rotation kept the same cookie")
	}
	header.Set("Cookie", newCookie.Name+"="+newCookie.Value)
	socket, response, err := websocket.Dial(ctx, second.URL+"/session", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatalf("rotated cookie dial = %v, response %v", err, response)
	}
	t.Cleanup(func() { socket.CloseNow() })
	if _, frame, err := socket.Read(ctx); err != nil || string(frame) != `{"type":"session.ready","data":{}}` {
		t.Fatalf("ready = %s, %v", frame, err)
	}
}
