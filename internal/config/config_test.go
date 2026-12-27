package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLoadOrigin(t *testing.T) {
	cases := []struct {
		address, origin, want string
	}{
		{"", "", "http://127.0.0.1:8737"},
		{"[::1]:9000", "", "http://[::1]:9000"},
		{"localhost:8737", "", "http://localhost:8737"},
		{"0.0.0.0:8737", "https://talk.example", "https://talk.example"},
		{"0.0.0.0:8737", "", ""},
		{":8737", "", ""},
		{"", "https://talk.example/", ""},
	}
	for _, test := range cases {
		t.Setenv("COLLOQUY_ADDRESS", test.address)
		t.Setenv("COLLOQUY_ORIGIN", test.origin)
		t.Setenv("COLLOQUY_TOKEN", strings.Repeat("a", MinimumTokenLength))
		config, err := Load(false)
		if config.Origin != test.want || (err == nil) != (test.want != "") {
			t.Errorf("Load(%q, %q) = %q, %v", test.address, test.origin, config.Origin, err)
		}
	}
}

func TestLoadToken(t *testing.T) {
	cases := []struct {
		name, address, origin, token string
		valid                        bool
	}{
		{"loopback without token", "", "", "", true},
		{"localhost without token", "localhost:8737", "", "", true},
		{"ipv6 loopback without token", "[::1]:9000", "", "", true},
		{"non-loopback without token", "0.0.0.0:8737", "https://talk.example", "", false},
		{"empty host without token", ":8737", "https://talk.example", "", false},
		{"loopback short token", "", "", strings.Repeat("a", MinimumTokenLength-1), false},
		{"non-loopback short token", "0.0.0.0:8737", "https://talk.example", strings.Repeat("a", MinimumTokenLength-1), false},
		{"loopback token", "", "", strings.Repeat("a", MinimumTokenLength), true},
		{"non-loopback token", "0.0.0.0:8737", "https://talk.example", strings.Repeat("a", MinimumTokenLength), true},
		{"maximum token", "", "", strings.Repeat("~", MaximumTokenLength), true},
		{"too long token", "", "", strings.Repeat("a", MaximumTokenLength+1), false},
		{"space in token", "", "", strings.Repeat("a", MinimumTokenLength-1) + " ", false},
		{"tab in token", "", "", strings.Repeat("a", MinimumTokenLength-1) + "\t", false},
		{"non-ascii token", "", "", strings.Repeat("α", MinimumTokenLength), false},
		{"del in token", "", "", strings.Repeat("a", MinimumTokenLength-1) + "\x7f", false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("COLLOQUY_ADDRESS", test.address)
			t.Setenv("COLLOQUY_ORIGIN", test.origin)
			t.Setenv("COLLOQUY_TOKEN", test.token)
			config, err := Load(true)
			if (err == nil) != test.valid {
				t.Fatalf("Load error = %v, want valid %v", err, test.valid)
			}
			if err != nil && test.token != "" && strings.Contains(err.Error(), test.token) {
				t.Fatalf("error exposes token: %v", err)
			}
			if test.valid && config.Token.Reveal() != test.token {
				t.Fatalf("Token = %q, want %q", config.Token.Reveal(), test.token)
			}
		})
	}
}

func TestSecretsAreRedacted(t *testing.T) {
	config := Config{Token: "hunter2", SonioxAPIKey: "hunter2", StavrobotAPIKey: "hunter2"}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{string(encoded), fmt.Sprintf("%v %+v %#v", config, config, config)} {
		if strings.Contains(output, "hunter2") {
			t.Errorf("secret leaked: %s", output)
		}
	}
}

func TestLoadTurnGrace(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  time.Duration
		valid bool
	}{
		{"default", "", 800 * time.Millisecond, true},
		{"disabled", "0", 0, true},
		{"custom", "250", 250 * time.Millisecond, true},
		{"negative", "-1", 0, false},
		{"decimal", "1.5", 0, false},
		{"invalid", "abc", 0, false},
		{"signed", "+5", 0, false},
		{"overflow", "9223372036855", 0, false},
		{"huge", "99999999999999999999", 0, false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("COLLOQUY_TURN_GRACE_MS", test.value)
			t.Setenv("COLLOQUY_ADDRESS", "")
			t.Setenv("COLLOQUY_ORIGIN", "")
			t.Setenv("COLLOQUY_TOKEN", "")
			config, err := Load(true)
			if (err == nil) != test.valid {
				t.Fatalf("Load(%q) error = %v", test.value, err)
			}
			if test.valid && config.TurnGrace != test.want {
				t.Fatalf("TurnGrace = %v, want %v", config.TurnGrace, test.want)
			}
		})
	}
}

func TestLoadSonioxSpeed(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  float64
		valid bool
	}{
		{"default", "", 0, true},
		{"minimum", "0.7", 0.7, true},
		{"maximum", "1.3", 1.3, true},
		{"decimal", "1.15", 1.15, true},
		{"below range", "0.69", 0, false},
		{"above range", "1.31", 0, false},
		{"zero", "0", 0, false},
		{"negative", "-1", 0, false},
		{"invalid", "abc", 0, false},
		{"nan", "NaN", 0, false},
		{"infinity", "Inf", 0, false},
		{"whitespace", " 1.0", 0, false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SONIOX_SPEED", test.value)
			t.Setenv("COLLOQUY_ADDRESS", "")
			t.Setenv("COLLOQUY_ORIGIN", "")
			t.Setenv("COLLOQUY_TOKEN", "")
			config, err := Load(true)
			if (err == nil) != test.valid {
				t.Fatalf("Load(%q) error = %v", test.value, err)
			}
			if test.valid && config.SonioxSpeed != test.want {
				t.Fatalf("SonioxSpeed = %v, want %v", config.SonioxSpeed, test.want)
			}
		})
	}
}
