// Command colloquy serves a single-user voice conversation in the browser.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"colloquy/internal/config"
	"colloquy/internal/server"
	"colloquy/internal/session"
	"colloquy/internal/soniox"
	"colloquy/internal/stavrobot"
	"colloquy/web"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	settings, err := config.Load()
	if err != nil {
		return err
	}
	services, err := newProviders(settings)
	if err != nil {
		return err
	}
	handler, err := newHandler(settings.Origin, services)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	httpServer := &http.Server{
		Addr:              settings.Address,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stopped := make(chan error, 1)
	go func() {
		<-ctx.Done()
		stopped <- httpServer.Shutdown(context.Background())
	}()

	log.Printf("open %s", settings.Origin)
	if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-stopped
}

type providers struct {
	recognizer  *soniox.Recognizer
	synthesizer *soniox.Synthesizer
	responder   *stavrobot.Client
}

func newProviders(settings config.Config) (providers, error) {
	recognizer, err := soniox.NewRecognizer(settings.SonioxAPIKey)
	if err != nil {
		return providers{}, err
	}
	synthesizer, err := soniox.NewSynthesizer(settings.SonioxAPIKey, settings.SonioxVoice)
	if err != nil {
		return providers{}, err
	}
	responder, err := stavrobot.New(settings.StavrobotURL, settings.StavrobotAPIKey, settings.StavrobotModel)
	if err != nil {
		return providers{}, err
	}
	return providers{recognizer, synthesizer, responder}, nil
}

func newHandler(origin string, services providers) (http.Handler, error) {
	assets, err := web.Assets()
	if err != nil {
		return nil, err
	}
	return server.New(origin, assets, session.New(services.recognizer, services.synthesizer, services.responder))
}
