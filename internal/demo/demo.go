// Package demo is a local stand-in for the assistant, for trying the voice
// conversation without one. Its replies depend only on the message.
package demo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"colloquy/internal/provider"
)

// wordInterval is faster than speech, so that a long reply is still arriving
// while its first sentences play.
const wordInterval = 150 * time.Millisecond

var _ provider.Responder = (*Responder)(nil)

// Responder is a provider.Responder that answers by itself.
type Responder struct {
	interval time.Duration
}

// New returns a responder that streams its replies one word at a time.
func New() *Responder {
	return &Responder{interval: wordInterval}
}

type script struct {
	echo, story, failure string
}

var english = script{
	echo:    "You said: ",
	story:   englishStory,
	failure: "This is a demonstration of a reply that breaks off. The next thing you should see is an error. ",
}

var greek = script{
	echo:    "Είπατε: ",
	story:   greekStory,
	failure: "Αυτή είναι μια δοκιμή απάντησης που διακόπτεται. Αμέσως μετά θα πρέπει να δείτε ένα σφάλμα. ",
}

// Respond implements provider.Responder.
func (r *Responder) Respond(ctx context.Context, message string, accepted func(), emit func(text string) error) error {
	accepted()
	replies := english
	if mainlyGreek(message) {
		replies = greek
	}
	words := keywords(message)
	switch {
	case slices.Contains(words, "fail") || slices.Contains(words, "αποτυχια"):
		if err := r.stream(ctx, replies.failure, emit); err != nil {
			return err
		}
		return errors.New("demo failure requested by the message")
	case slices.Contains(words, "story") || slices.Contains(words, "ιστορια"):
		return r.stream(ctx, replies.story, emit)
	default:
		return r.stream(ctx, replies.echo+message, emit)
	}
}

func (r *Responder) stream(ctx context.Context, text string, emit func(text string) error) error {
	for _, word := range strings.SplitAfter(text, " ") {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.interval):
		}
		if err := emit(word); err != nil {
			return err
		}
	}
	return nil
}

// keywords returns the words of message in lower case and without the accent on
// iota, which speech recognition and capitals do not always keep.
func keywords(message string) []string {
	folded := strings.ReplaceAll(strings.ToLower(message), "ί", "ι")
	return strings.FieldsFunc(folded, func(r rune) bool { return !unicode.IsLetter(r) })
}

func mainlyGreek(message string) bool {
	greek, latin := 0, 0
	for _, r := range message {
		switch {
		case unicode.Is(unicode.Greek, r):
			greek++
		case unicode.Is(unicode.Latin, r):
			latin++
		}
	}
	return greek > latin
}
