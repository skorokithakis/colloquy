// Package config reads the server-only runtime settings from the environment.
// Nothing in this package may be sent to the browser.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
)

const defaultAddress = "127.0.0.1:8737"

// Secret is a credential that redacts itself when formatted, logged or
// serialised. Use Reveal only where the value is sent to its provider.
type Secret string

// Reveal returns the credential itself.
func (s Secret) Reveal() string { return string(s) }

// Format implements fmt.Formatter so that no verb prints the credential.
func (s Secret) Format(state fmt.State, _ rune) { fmt.Fprint(state, "[redacted]") }

// MarshalText implements encoding.TextMarshaler for JSON and structured logs.
func (s Secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// Config holds the runtime settings. Provider settings are validated by the
// adapters that use them.
type Config struct {
	// Address is the TCP address to listen on.
	Address string
	// Origin is the only web origin the browser may use, such as
	// "http://127.0.0.1:8737".
	Origin string

	SonioxAPIKey Secret
	SonioxVoice  string
	// SonioxRegion is empty for the US.
	SonioxRegion string

	// Demo replaces the assistant with a local responder. The Stavrobot
	// settings are then left empty.
	Demo            bool
	StavrobotURL    string
	StavrobotAPIKey Secret
	StavrobotModel  string
}

// Load reads the settings from the environment. With demo, it does not read the
// Stavrobot variables.
func Load(demo bool) (Config, error) {
	config := Config{
		Address:      os.Getenv("COLLOQUY_ADDRESS"),
		Origin:       os.Getenv("COLLOQUY_ORIGIN"),
		SonioxAPIKey: Secret(os.Getenv("SONIOX_API_KEY")),
		SonioxVoice:  os.Getenv("SONIOX_VOICE"),
		SonioxRegion: os.Getenv("SONIOX_REGION"),
		Demo:         demo,
	}
	if !demo {
		config.StavrobotURL = os.Getenv("STAVROBOT_URL")
		config.StavrobotAPIKey = Secret(os.Getenv("STAVROBOT_API_KEY"))
		config.StavrobotModel = os.Getenv("STAVROBOT_MODEL")
	}
	if config.Address == "" {
		config.Address = defaultAddress
	}
	host, _, err := net.SplitHostPort(config.Address)
	if err != nil {
		return Config{}, fmt.Errorf("COLLOQUY_ADDRESS: %w", err)
	}
	if config.Origin == "" {
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return Config{}, fmt.Errorf("COLLOQUY_ORIGIN is required when COLLOQUY_ADDRESS is not loopback")
		}
		config.Origin = "http://" + config.Address
	}
	origin, err := url.Parse(config.Origin)
	if err != nil {
		return Config{}, fmt.Errorf("COLLOQUY_ORIGIN: %w", err)
	}
	if (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" ||
		config.Origin != origin.Scheme+"://"+origin.Host {
		return Config{}, fmt.Errorf("COLLOQUY_ORIGIN must be http(s)://host[:port] with nothing after it")
	}
	return config, nil
}
