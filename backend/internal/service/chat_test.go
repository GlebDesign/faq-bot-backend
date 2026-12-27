package service

import (
	"strings"
	"testing"
)

func TestValidChatMessage(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		valid         bool
	}{
		{"one rune", "я", true},
		{"cyrillic", strings.Repeat("ё", 4000), true},
		{"mixed", strings.Repeat("Aя🙂界", 1000), true},
		{"over limit", strings.Repeat("я", 4001), false},
		{"spaces count", strings.Repeat("🙂", 4000) + " ", false},
		{"empty", "", false},
		{"whitespace", "\t\u00a0 ", false},
		{"NUL", "a\x00b", false},
		{"invalid UTF-8", "a\xffb", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if validChatMessage(tc.message) != tc.valid {
				t.Fatalf("want valid=%t", tc.valid)
			}
		})
	}
}
