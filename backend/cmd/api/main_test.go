package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSIGTERM(t *testing.T) {
	if os.Getenv("FAQ_API_TEST_CHILD") == "1" {
		main()
		return
	}
	t.Run("health-only", func(t *testing.T) {
		checkAPIStartupAndShutdown(t, nil)
	})
	t.Run("authenticated-support", func(t *testing.T) {
		dsn := os.Getenv("TEST_DATABASE_URL")
		if dsn == "" {
			t.Skip("TEST_DATABASE_URL is required")
		}
		checkAPIStartupAndShutdown(t, []string{
			"DATABASE_URL=" + dsn,
			"SUPABASE_URL=https://supabase.example.invalid",
			"SUPABASE_KEY=local-test-key",
			"AUTH_ORIGIN=https://faq.example.invalid",
			"AGENT_CURSOR_KEY=0123456789abcdef0123456789abcdef",
		})
	})
}

func checkAPIStartupAndShutdown(t *testing.T, authEnv []string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSIGTERM$")
	env := slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "DATABASE_URL", "DOCUMENT_STORAGE", "AMQP_URL", "AMQP_RESULTS_EXCHANGE_TYPE", "SUPABASE_URL", "SUPABASE_KEY", "AUTH_ORIGIN", "AUTH_ALLOW_INSECURE_HTTP", "AGENT_CURSOR_KEY":
			return true
		default:
			return false
		}
	})
	cmd.Env = append(env, "FAQ_API_TEST_CHILD=1", "APP_ENV=development",
		"HTTP_LISTEN_ADDR="+address, "HTTP_SHUTDOWN_TIMEOUT=2s")
	cmd.Env = append(cmd.Env, authEnv...)
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waiting := false
	defer func() {
		_ = cmd.Process.Kill()
		if !waiting {
			_ = cmd.Wait()
		}
	}()
	client := &http.Client{Timeout: 100 * time.Millisecond}
	ready := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		response, err := client.Get("http://" + address + "/health/ready")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ready {
		t.Fatal("server did not become ready")
	}
	if len(authEnv) != 0 {
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/auth/session"},
			{http.MethodGet, "/api/v1/agents"},
			{http.MethodGet, "/api/v1/agents/1/documents"},
			{http.MethodGet, "/api/v1/agents/1/widget-settings"},
			{http.MethodGet, "/api/v1/agents/1/conversations"},
			{http.MethodGet, "/api/v1/packages"},
			{http.MethodGet, "/api/v1/contact-requests"},
			{http.MethodGet, "/api/v1/widget/messages"},
			{http.MethodGet, "/api/v1/audit-events"},
			{http.MethodGet, "/api/v1/audit-events/00000000-0000-4000-8000-000000000001"},
			{http.MethodPost, "/api/v1/support/tickets"},
			{http.MethodGet, "/api/v1/support/tickets"},
			{http.MethodGet, "/api/v1/support/tickets/00000000-0000-4000-8000-000000000001"},
			{http.MethodPatch, "/api/v1/platform/support/tickets/00000000-0000-4000-8000-000000000001"},
		} {
			req, err := http.NewRequestWithContext(t.Context(), route.method, "http://"+address+route.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if route.path != "/api/v1/widget/messages" {
				req.Header.Set("Origin", "https://faq.example.invalid")
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if err := res.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s %s: got %d, want 401", route.method, route.path, res.StatusCode)
			}
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	waiting = true
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("SIGTERM exit: %v\n%s", err, logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown timed out")
	}
	if !bytes.Contains(logs.Bytes(), []byte("API shutting down")) || !bytes.Contains(logs.Bytes(), []byte("API stopped")) {
		t.Fatal("shutdown lifecycle not logged")
	}
}

func TestStopBackgroundWaitsForExit(t *testing.T) {
	cancelled := make(chan struct{})
	release := make(chan struct{})
	stop := startBackground(t.Context(), func(ctx context.Context) {
		<-ctx.Done()
		close(cancelled)
		<-release
	})
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("stop did not cancel the worker")
	}
	select {
	case <-stopped:
		t.Error("stop returned before the worker exited")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("stop did not return after worker exit")
	}
}

func TestBackgroundParentCancellation(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	exited := make(chan struct{})
	stop := startBackground(parent, func(ctx context.Context) {
		<-ctx.Done()
		close(exited)
	})
	defer stop()
	cancel()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("worker ignored parent cancellation")
	}
}
