// Command testserver is a test-only server harness. It runs the real demo
// server with local fake speech services so browser checks never contact
// Soniox, Stavrobot or a live microphone. It is not built into colloquy.
package main

import (
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"colloquy/internal/config"
	"colloquy/internal/demo"
	"colloquy/internal/server"
	"colloquy/internal/session"
	"colloquy/internal/soniox"
	"colloquy/web"
)

type recordings struct {
	mu    sync.Mutex
	texts []string
}

func (r *recordings) add(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.texts = append(r.texts, text)
}

func (r *recordings) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.texts...)
}

func recognize(writer http.ResponseWriter, request *http.Request) {
	socket, err := websocket.Accept(writer, request, nil)
	if err != nil {
		return
	}
	defer socket.CloseNow()
	ctx := request.Context()
	for {
		kind, frame, err := socket.Read(ctx)
		if err != nil {
			return
		}
		if kind == websocket.MessageText && strings.Contains(string(frame), `"ping"`) {
			if err := socket.Write(ctx, websocket.MessageText, []byte(`{"type":"pong"}`)); err != nil {
				return
			}
		}
	}
}

func synthesize(recordings *recordings) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		socket, err := websocket.Accept(writer, request, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		ctx := request.Context()
		var message struct {
			Text string `json:"text"`
		}
		for range 2 {
			_, frame, err := socket.Read(ctx)
			if err != nil {
				return
			}
			if err := json.Unmarshal(frame, &message); err != nil {
				return
			}
		}
		recordings.add(message.Text)
		if err := socket.Write(ctx, websocket.MessageText, []byte(`{"audio":"AQI=","audio_end":true}`)); err != nil {
			return
		}
		socket.Write(ctx, websocket.MessageText, []byte(`{"terminated":true}`))
	}
}

func startSpeechServices(recordings *recordings) (*http.Server, string, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/recognize", recognize)
	mux.HandleFunc("/synthesize", synthesize(recordings))
	httpServer := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("speech services: %v", err)
		}
	}()
	return httpServer, "ws://" + listener.Addr().String(), nil
}

func main() {
	settings, err := config.Load(true)
	if err != nil {
		log.Fatal(err)
	}
	host, port, err := net.SplitHostPort(settings.Address)
	if err != nil || host != "127.0.0.1" {
		log.Fatalf("test harness must bind literal 127.0.0.1, not %q", settings.Address)
	}
	origin, err := url.Parse(settings.Origin)
	if err != nil {
		log.Fatal(err)
	}
	recordings := &recordings{}
	speechServer, speechURL, err := startSpeechServices(recordings)
	if err != nil {
		log.Fatal(err)
	}
	defer speechServer.Close()

	recognizer, err := soniox.NewRecognizer(settings.SonioxAPIKey, settings.SonioxRegion)
	if err != nil {
		log.Fatal(err)
	}
	recognizer.URL = speechURL + "/recognize"
	synthesizer, err := soniox.NewSynthesizer(settings.SonioxAPIKey, settings.SonioxVoice, settings.SonioxRegion, settings.SonioxSpeed)
	if err != nil {
		log.Fatal(err)
	}
	synthesizer.URL = speechURL + "/synthesize"

	assets, err := web.Assets()
	if err != nil {
		log.Fatal(err)
	}
	sessionFunc := session.New(recognizer, synthesizer, demo.New(), settings.TurnGrace)
	app, err := server.New(settings.Origin, settings.Token, assets, sessionFunc)
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__synthesized", func(writer http.ResponseWriter, request *http.Request) {
		if !strings.EqualFold(request.Host, origin.Host) {
			http.Error(writer, "open "+settings.Origin+" instead", http.StatusMisdirectedRequest)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(writer).Encode(recordings.all())
	})
	mux.Handle("/", app)

	httpServer := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("test harness open %s", settings.Origin)
	if err := httpServer.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
