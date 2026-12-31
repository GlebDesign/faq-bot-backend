package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	for _, key := range []string{"APP_ENV", "HTTP_LISTEN_ADDR", "HTTP_SHUTDOWN_TIMEOUT", "DATABASE_URL", "MIGRATIONS_PATH", "TRIAL_REQUESTS", "TRIAL_DAYS", "AI_ADDRESS", "AI_SERVER_NAME", "AI_TLS_DIR", "AI_TIMEOUT", "DOCUMENT_STORAGE", "AMQP_RESULTS_EXCHANGE_TYPE"} {
		value, exists := os.LookupEnv(key)
		t.Cleanup(func() {
			if exists {
				_ = os.Setenv(key, value)
			} else {
				_ = os.Unsetenv(key)
			}
		})
		_ = os.Unsetenv(key)
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Environment != "development" || c.ListenAddr != "127.0.0.1:8080" || c.ShutdownTimeout != 10*time.Second || c.TrialRequests != 25 || c.TrialDays != 14 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.AMQPResultsExchangeType != "direct" {
		t.Fatalf("unexpected AMQP results exchange type: %s", c.AMQPResultsExchangeType)
	}
	if c.AITimeout != 5*time.Second {
		t.Fatalf("unexpected AI timeout: %s", c.AITimeout)
	}
}

func TestConfig(t *testing.T) {
	for _, c := range []struct{ key, value string }{
		{"APP_ENV", ""}, {"APP_ENV", "invalid"}, {"HTTP_LISTEN_ADDR", ""},
		{"HTTP_LISTEN_ADDR", "localhost"}, {"HTTP_LISTEN_ADDR", ":0"},
		{"HTTP_LISTEN_ADDR", ":65536"}, {"HTTP_LISTEN_ADDR", "bad.invalid:8080"},
		{"HTTP_SHUTDOWN_TIMEOUT", ""}, {"HTTP_SHUTDOWN_TIMEOUT", "wrong"},
		{"HTTP_SHUTDOWN_TIMEOUT", "0s"}, {"HTTP_SHUTDOWN_TIMEOUT", "-1s"}, {"HTTP_SHUTDOWN_TIMEOUT", "2m"},
		{"TRIAL_REQUESTS", "0"}, {"TRIAL_REQUESTS", "2147483648"}, {"TRIAL_DAYS", ""}, {"TRIAL_DAYS", "36501"},
		{"AI_TIMEOUT", "0s"}, {"AI_TIMEOUT", "21s"}, {"AMQP_RESULTS_EXCHANGE_TYPE", "fanout"},
	} {
		t.Run(c.key+"/"+c.value, func(t *testing.T) {
			t.Setenv("APP_ENV", "development")
			t.Setenv("HTTP_LISTEN_ADDR", "127.0.0.1:8080")
			t.Setenv("HTTP_SHUTDOWN_TIMEOUT", "10s")
			t.Setenv(c.key, c.value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), c.key) {
				t.Fatalf("expected configuration error for %s", c.key)
			}
		})
	}
	t.Run("explicit", func(t *testing.T) {
		t.Setenv("APP_ENV", "production")
		t.Setenv("DATABASE_URL", "postgres://fixture.invalid/faq")
		t.Setenv("HTTP_LISTEN_ADDR", "[::1]:9090")
		t.Setenv("AMQP_RESULTS_EXCHANGE_TYPE", "topic")
		t.Setenv("HTTP_SHUTDOWN_TIMEOUT", "2s")
		t.Setenv("TRIAL_REQUESTS", "42")
		t.Setenv("TRIAL_DAYS", "7")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Environment != "production" || c.ListenAddr != "[::1]:9090" || c.ShutdownTimeout != 2*time.Second || c.TrialRequests != 42 || c.TrialDays != 7 || c.AMQPResultsExchangeType != "topic" {
			t.Fatal("explicit config ignored")
		}
	})
}

func TestDatabaseConfig(t *testing.T) {
	for _, key := range []string{"DATABASE_URL", "MIGRATIONS_PATH"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("APP_ENV", "development")
			t.Setenv(key, "")
			if _, err := Load(); err == nil {
				t.Fatalf("empty %s accepted", key)
			}
		})
	}
	t.Run("production_requires_database", func(t *testing.T) {
		old, exists := os.LookupEnv("DATABASE_URL")
		t.Cleanup(func() {
			if exists {
				_ = os.Setenv("DATABASE_URL", old)
			} else {
				_ = os.Unsetenv("DATABASE_URL")
			}
		})
		_ = os.Unsetenv("DATABASE_URL")
		t.Setenv("APP_ENV", "production")
		if _, err := Load(); err == nil {
			t.Fatal("production started without database")
		}
	})
}

func TestAgentCursorKey(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("DATABASE_URL", "postgres://fixture.invalid/test")
	t.Setenv("SUPABASE_URL", "https://fixture.invalid")
	t.Setenv("SUPABASE_KEY", "synthetic-provider")
	t.Setenv("AUTH_ORIGIN", "https://fixture.invalid")
	for _, key := range []string{"", "secret-too-short", strings.Repeat("a", 31), strings.Repeat("я", 16), strings.Repeat("a", 32)} {
		t.Setenv("AGENT_CURSOR_KEY", key)
		c, err := Load()
		if len(key) < 32 {
			if err == nil || !strings.Contains(err.Error(), "AGENT_CURSOR_KEY") || strings.Contains(err.Error(), key) && key != "" {
				t.Fatal("unsafe or missing cursor key validation")
			}
			continue
		}
		if err != nil || string(c.AgentCursorKey) != key {
			t.Fatal("valid cursor key rejected")
		}
	}
}

func TestDocumentStorageConfig(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("AMQP_URL", "")
	t.Setenv("DATABASE_URL", "postgres://fixture.invalid/faq")
	t.Setenv("DOCUMENT_STORAGE", "postgres")
	cfg, err := Load()
	if err != nil || cfg.DocumentStorage != "postgres" {
		t.Fatalf("document storage not configured: %v", err)
	}
	t.Setenv("DOCUMENT_STORAGE", "unknown")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DOCUMENT_STORAGE") {
		t.Fatal("unknown storage type was accepted")
	}
}

func TestAuthURLRejectsEmptyFragment(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("DATABASE_URL", "postgres://fixture.invalid/test")
	t.Setenv("AGENT_CURSOR_KEY", strings.Repeat("x", 32))
	t.Setenv("SUPABASE_KEY", "test")
	t.Setenv("SUPABASE_URL", "https://fixture.invalid")
	t.Setenv("AUTH_ORIGIN", "https://fixture.invalid")
	for _, name := range []string{"SUPABASE_URL", "AUTH_ORIGIN", "WIDGET_FRAME_ORIGIN"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "https://fixture.invalid#")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatal("empty fragment accepted")
			}
		})
	}
}
