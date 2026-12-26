package session

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maximumPhraseRunes bounds one synthesis request, so that text without
// punctuation is still spoken as it arrives.
const maximumPhraseRunes = 240

// sentenceEnds includes ";" and U+037E, which are the Greek question mark.
const sentenceEnds = ".!?…;\u037e"

// splitPhrases returns the complete phrases at the start of text and the rest.
func splitPhrases(text string) (phrases []string, rest string) {
	runes := []rune(text)
	for end := phraseEnd(runes); end > 0; end = phraseEnd(runes) {
		phrases = append(phrases, string(runes[:end]))
		runes = runes[end:]
	}
	return phrases, string(runes)
}

// phraseEnd returns the length of the first complete phrase, or zero. A sentence
// mark counts only when followed by space, so that "3.5" stays whole.
func phraseEnd(runes []rune) int {
	lastSpace := 0
	for index, r := range runes[:min(len(runes), maximumPhraseRunes)] {
		if r == '\n' || unicode.IsSpace(r) && index > 0 && strings.ContainsRune(sentenceEnds, runes[index-1]) {
			return index + 1
		}
		if unicode.IsSpace(r) {
			lastSpace = index + 1
		}
	}
	if len(runes) <= maximumPhraseRunes {
		return 0
	}
	if lastSpace > 0 {
		return lastSpace
	}
	return maximumPhraseRunes
}

func endsSentence(text string) bool {
	last, _ := utf8.DecodeLastRuneInString(strings.TrimRightFunc(text, unicode.IsSpace))
	return strings.ContainsRune(sentenceEnds, last)
}

func speakable(text string) bool {
	return slices.ContainsFunc([]rune(text), func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}
