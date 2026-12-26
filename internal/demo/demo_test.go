package demo

import (
	"context"
	"strings"
	"testing"
)

func TestKeywordsAndLanguage(t *testing.T) {
	for message, want := range map[string]struct {
		prefix string
		failed bool
	}{
		"Tell me a STORY, please.": {prefix: "Once there was"},
		"Πες μου μια ΙΣΤΟΡΙΑ!":     {prefix: "Μια φορά"},
		"Ιστορία;":                 {prefix: "Μια φορά"},
		"Fail.":                    {prefix: "This is a demonstration", failed: true},
		"Αποτυχία, τώρα.":          {prefix: "Αυτή είναι", failed: true},
		"A history lesson":         {prefix: "You said: A history lesson"},
		"Καλημέρα Bob":             {prefix: "Είπατε: Καλημέρα Bob"},
	} {
		var reply strings.Builder
		err := (&Responder{}).Respond(context.Background(), message, func() {}, func(text string) error {
			reply.WriteString(text)
			return nil
		})
		if !strings.HasPrefix(reply.String(), want.prefix) || (err != nil) != want.failed {
			t.Errorf("%q: %q, %v", message, reply.String(), err)
		}
	}
}
