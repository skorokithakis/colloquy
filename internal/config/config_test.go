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
		{"0.0.0.0:8737", "https://talk.example", "https://talk.example"},
		{"0.0.0.0:8737", "", ""},
		{":8737", "", ""},
		{"", "https://talk.example/", ""},
	}
	for _, test := range cases {
		t.Setenv("COLLOQUY_ADDRESS", test.address)
		t.Setenv("COLLOQUY_ORIGIN", test.origin)
		config, err := Load(false)
		if config.Origin != test.want || (err == nil) != (test.want != "") {
			t.Errorf("Load(%q, %q) = %q, %v", test.address, test.origin, config.Origin, err)
		}
	}
}

func TestSecretsAreRedacted(t *testing.T) {
	config := Config{SonioxAPIKey: "hunter2", StavrobotAPIKey: "hunter2"}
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

func TestLoadStavrobotSteer(t *testing.T) {
	cases := map[string]struct {
		value string
		want  bool
		valid bool
	}{
		"default": {"", false, true},
		"false":   {"false", false, true},
		"true":    {"true", true, true},
		"invalid": {"yes", false, false},
		"case":    {"TRUE", false, false},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("COLLOQUY_ADDRESS", "")
			t.Setenv("COLLOQUY_ORIGIN", "")
			t.Setenv("COLLOQUY_TURN_GRACE_MS", "")
			t.Setenv("STAVROBOT_STEER", test.value)
			config, err := Load(false)
			if (err == nil) != test.valid {
				t.Fatalf("Load(%q) error = %v", test.value, err)
			}
			if test.valid && config.StavrobotSteer != test.want {
				t.Fatalf("StavrobotSteer = %t, want %t", config.StavrobotSteer, test.want)
			}
		})
	}
	t.Run("demo ignores setting", func(t *testing.T) {
		t.Setenv("COLLOQUY_ADDRESS", "")
		t.Setenv("COLLOQUY_ORIGIN", "")
		t.Setenv("COLLOQUY_TURN_GRACE_MS", "")
		t.Setenv("STAVROBOT_STEER", "invalid")
		config, err := Load(true)
		if err != nil || config.StavrobotSteer {
			t.Fatalf("Load(true) = %t, %v", config.StavrobotSteer, err)
		}
	})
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
