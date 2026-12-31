package service

import (
	"strings"
	"testing"

	"faqbot/backend/internal/models"
)

func TestValidWidgetConfig(t *testing.T) {
	cfg := DefaultWidgetConfig()
	if !validWidgetConfig(cfg) {
		t.Fatal("default config is invalid")
	}
	cfg.Name = "https://example.test/<b>agent</b>"
	cfg.Greeting = "<script>alert(1)</script>"
	if !validWidgetConfig(cfg) {
		t.Fatal("URL-like and HTML-like text should remain ordinary text")
	}
	cfg = DefaultWidgetConfig()
	asset := "_avatar"
	cfg.AvatarAssetID = &asset
	if validWidgetConfig(cfg) {
		t.Fatal("avatar id beginning with underscore was accepted")
	}
	asset = "a_1"
	if !validWidgetConfig(cfg) {
		t.Fatal("valid avatar id was rejected")
	}
	asset = strings.Repeat("x", 80)
	cfg.ButtonLabel = strings.Repeat("я", 40)
	if !validWidgetConfig(cfg) {
		t.Fatal("valid avatar and label at length limits rejected")
	}
	cases := []struct {
		name string
		edit func()
	}{
		{"long avatar", func() { asset = strings.Repeat("x", 81); cfg.AvatarAssetID = &asset }},
		{"non-ASCII avatar", func() { asset = "aя"; cfg.AvatarAssetID = &asset }},
		{"long label", func() { cfg.ButtonLabel = strings.Repeat("я", 41) }},
		{"blank greeting", func() { cfg.Greeting = "\u2003" }},
		{"embedded NUL", func() { cfg.Placeholder = "a\x00b" }},
		{"nonhex color", func() { cfg.TextColor = "#12345g" }},
		{"unknown schema", func() { cfg.SchemaVersion = 2 }},
		{"invalid color", func() { cfg.PrimaryColor = "red" }},
		{"font size below range", func() { cfg.FontSize = 11 }},
		{"negative offset", func() { cfg.OffsetX = -1 }},
		{"empty name", func() { cfg.Name = " " }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg = DefaultWidgetConfig()
			tc.edit()
			if validWidgetConfig(cfg) {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

func TestWidgetConfigMutationRequiresOwnerOrAdmin(t *testing.T) {
	configs := NewWidgetConfigs(nil, nil, nil, nil)
	scope := Scope{accountID: "00000000-0000-4000-8000-000000000001", actorID: "00000000-0000-4000-8000-000000000002", role: "member"}
	_, err := configs.Mutate(t.Context(), scope, "00000000-0000-4000-8000-000000000003", "reset", "key", 1, models.WidgetConfig{})
	if err != ErrForbidden {
		t.Fatalf("got %v, want forbidden", err)
	}
}
