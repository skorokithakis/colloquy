package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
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
