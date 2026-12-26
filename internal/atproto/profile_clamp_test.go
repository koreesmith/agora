package atproto

import (
	"strings"
	"testing"
)

func TestClampProfileTextKeepsShortText(t *testing.T) {
	if got := clampProfileText("short", maxProfileBioLen); got != "short" {
		t.Fatalf("got %q", got)
	}
	exact := strings.Repeat("a", maxProfileBioLen)
	if got := clampProfileText(exact, maxProfileBioLen); got != exact {
		t.Fatal("text at the limit must be left alone")
	}
}

func TestClampProfileTextCutsToLimit(t *testing.T) {
	long := strings.Repeat("word ", 80)
	got := clampProfileText(long, maxProfileBioLen)
	if n := len([]rune(got)); n > maxProfileBioLen {
		t.Fatalf("got %d runes, want at most %d", n, maxProfileBioLen)
	}
	if !strings.HasSuffix(got, "\u2026") || strings.HasSuffix(got, " \u2026") {
		t.Fatalf("want an ellipsis straight after the last word, got %q", got[len(got)-8:])
	}
}

func TestClampProfileTextDoesNotLeaveDanglingJoiner(t *testing.T) {
	s := strings.Repeat("a", maxProfileNameLen-2) + "\U0001F468\u200d\U0001F469"
	got := clampProfileText(s, maxProfileNameLen)
	if strings.Contains(got, "\u200d\u2026") {
		t.Fatalf("dangling joiner in %q", got)
	}
	if n := len([]rune(got)); n > maxProfileNameLen {
		t.Fatalf("got %d runes", n)
	}
}
