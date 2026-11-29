package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestQuoteTokenShortUnchanged(t *testing.T) {
	if got, want := quoteToken("openai"), `"openai"`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestQuoteTokenCapsAtFortyBytes(t *testing.T) {
	got := quoteToken(strings.Repeat("a", 100))
	want := `"` + strings.Repeat("a", 40) + `"`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestQuoteTokenKeepsMultiByteCharWhole(t *testing.T) {
	// "a" + 30 x "é" (2 bytes each): byte 40 is the second byte of an "é",
	// so a plain s[:40] would split it.
	got := quoteToken("a" + strings.Repeat("é", 30))
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8: %q", got)
	}
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("contains U+FFFD: %q", got)
	}
	want := `"` + "a" + strings.Repeat("é", 19) + `"`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestQuoteTokenReplacesControlBytes(t *testing.T) {
	got := quoteToken("a\x1b[31mb\n")
	want := `"a?[31mb?"`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
