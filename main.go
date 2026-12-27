// Command colloquy serves a single-user voice conversation in the browser.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"colloquy/internal/config"
	"colloquy/internal/demo"
	"colloquy/internal/provider"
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

func loadSettings(arguments []string) (config.Config, error) {
	flags := flag.NewFlagSet("colloquy", flag.ContinueOnError)
	demoMode := flags.Bool("demo", false, "answer with a local demo responder instead of Stavrobot")
	if err := flags.Parse(arguments); err != nil {
		return config.Config{}, err
	}
	if flags.NArg() > 0 {
		return config.Config{}, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return config.Load(*demoMode)
}

func run() error {
	settings, err := loadSettings(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	services, err := newProviders(settings)
	if err != nil {
		return err
	}
	handler, err := newHandler(settings.Origin, services, settings.TurnGrace)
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

	if settings.Demo {
		log.Print("demo mode: replies come from a local responder, not Stavrobot")
	}
	log.Printf("open %s", settings.Origin)
	if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-stopped
}

type providers struct {
	recognizer  *soniox.Recognizer
	synthesizer *soniox.Synthesizer
	responder   provider.Responder
}

func newProviders(settings config.Config) (providers, error) {
	recognizer, err := soniox.NewRecognizer(settings.SonioxAPIKey, settings.SonioxRegion)
	if err != nil {
		return providers{}, err
	}
	synthesizer, err := soniox.NewSynthesizer(settings.SonioxAPIKey, settings.SonioxVoice, settings.SonioxRegion)
	if err != nil {
		return providers{}, err
	}
	var responder provider.Responder = demo.New()
	if !settings.Demo {
		responder, err = stavrobot.New(settings.StavrobotURL, settings.StavrobotAPIKey, settings.StavrobotModel, settings.StavrobotSteer)
		if err != nil {
			return providers{}, err
		}
	}
	return providers{recognizer, synthesizer, responder}, nil
}

func newHandler(origin string, services providers, turnGrace time.Duration) (http.Handler, error) {
	assets, err := web.Assets()
	if err != nil {
		return nil, err
	}
	return server.New(origin, assets, session.New(services.recognizer, services.synthesizer, services.responder, turnGrace))
}
