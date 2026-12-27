// Package config reads the server-only runtime settings from the environment.
// Nothing in this package may be sent to the browser.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"time"
)

const (
	defaultAddress   = "127.0.0.1:8737"
	defaultTurnGrace = 800 * time.Millisecond
	// minimumSonioxSpeed and maximumSonioxSpeed bound SONIOX_SPEED.
	minimumSonioxSpeed = 0.7
	maximumSonioxSpeed = 1.3
	// MinimumTokenLength and MaximumTokenLength bound COLLOQUY_TOKEN in bytes.
	MinimumTokenLength = 32
	MaximumTokenLength = 1024
)

// Secret is a credential that redacts itself when formatted, logged or
// serialised. Use Reveal only where the value is sent to its provider.
type Secret string

// Reveal returns the credential itself.
func (s Secret) Reveal() string { return string(s) }

// Format implements fmt.Formatter so that no verb prints the credential.
func (s Secret) Format(state fmt.State, _ rune) { fmt.Fprint(state, "[redacted]") }

// MarshalText implements encoding.TextMarshaler for JSON and structured logs.
func (s Secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// ValidateToken checks a configured session token, which must be 32 to 1024
// visible ASCII characters without spaces so that both a form and a bearer
// header can submit it. An empty token is left to the caller to allow only on
// loopback.
func ValidateToken(token Secret) error {
	if token == "" {
		return nil
	}
	value := token.Reveal()
	if len(value) < MinimumTokenLength || len(value) > MaximumTokenLength {
		return fmt.Errorf("COLLOQUY_TOKEN must be %d to %d visible ASCII characters without spaces", MinimumTokenLength, MaximumTokenLength)
	}
	for index := 0; index < len(value); index++ {
		if value[index] < '!' || value[index] > '~' {
			return fmt.Errorf("COLLOQUY_TOKEN must be %d to %d visible ASCII characters without spaces", MinimumTokenLength, MaximumTokenLength)
		}
	}
	return nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Config holds the runtime settings. Provider settings are validated by the
// adapters that use them.
type Config struct {
	// Address is the TCP address to listen on.
	Address string
	// Origin is the only web origin the browser may use, such as
	// "http://127.0.0.1:8737".
	Origin string
	// Token authenticates sessions and browser login. Required off loopback,
	// optional on loopback, and empty means loopback sessions need no token.
	Token Secret
	// TurnGrace is how long a finalized spoken phrase waits for resumed speech
	// before it is submitted. Zero disables the wait.
	TurnGrace time.Duration

	SonioxAPIKey Secret
	SonioxVoice  string
	// SonioxRegion is empty for the US.
	SonioxRegion string
	// SonioxSpeed is the speaking rate from 0.7 to 1.3. Zero omits the field,
	// leaving Soniox's default.
	SonioxSpeed float64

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
		Token:        Secret(os.Getenv("COLLOQUY_TOKEN")),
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
	turnGrace, err := parseTurnGrace(os.Getenv("COLLOQUY_TURN_GRACE_MS"))
	if err != nil {
		return Config{}, err
	}
	config.TurnGrace = turnGrace
	speed, err := parseSonioxSpeed(os.Getenv("SONIOX_SPEED"))
	if err != nil {
		return Config{}, err
	}
	config.SonioxSpeed = speed
	host, _, err := net.SplitHostPort(config.Address)
	if err != nil {
		return Config{}, fmt.Errorf("COLLOQUY_ADDRESS: %w", err)
	}
	loopback := isLoopback(host)
	if err := ValidateToken(config.Token); err != nil {
		return Config{}, err
	}
	if config.Token == "" && !loopback {
		return Config{}, fmt.Errorf("COLLOQUY_TOKEN is required when COLLOQUY_ADDRESS is not loopback")
	}
	if config.Origin == "" {
		if !loopback {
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

func parseSonioxSpeed(value string) (float64, error) {
	if value == "" {
		return 0, nil
	}
	speed, err := strconv.ParseFloat(value, 64)
	// Written as a negated range so that NaN, which fails every comparison, is
	// rejected too.
	if err != nil || !(speed >= minimumSonioxSpeed && speed <= maximumSonioxSpeed) {
		return 0, fmt.Errorf("SONIOX_SPEED must be a number from %g to %g", minimumSonioxSpeed, maximumSonioxSpeed)
	}
	return speed, nil
}

func parseTurnGrace(value string) (time.Duration, error) {
	if value == "" {
		return defaultTurnGrace, nil
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return 0, fmt.Errorf("COLLOQUY_TURN_GRACE_MS must be a non-negative whole number of milliseconds")
		}
	}
	milliseconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("COLLOQUY_TURN_GRACE_MS must be a non-negative whole number of milliseconds")
	}
	const maximumMilliseconds int64 = (1<<63 - 1) / int64(time.Millisecond)
	if milliseconds > maximumMilliseconds {
		return 0, fmt.Errorf("COLLOQUY_TURN_GRACE_MS is too large")
	}
	return time.Duration(milliseconds) * time.Millisecond, nil
}
