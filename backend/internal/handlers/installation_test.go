package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

type deadlineWriter struct {
	*httptest.ResponseRecorder
	read, write time.Time
}

func (w *deadlineWriter) SetReadDeadline(v time.Time) error  { w.read = v; return nil }
func (w *deadlineWriter) SetWriteDeadline(v time.Time) error { w.write = v; return nil }

func TestSlowUploadSQL(t *testing.T) {
	f := newAgentFixture(t)
	c := f.login(t, "upload@example.org")
	id := documentAgent(t, f, c, "slow")
	docs := service.NewDocuments(f.pool, repository.NewDocumentUploads(f.pool), &documentTestStorage{}, f.store, f.audit, agentCursorKey)
	h := NewDocumentHandler(f.auth, docs, agentOrigin)
	req := httptest.NewRequest("POST", "/api/v1/agents/"+id+"/documents/upload", nil)
	req.AddCookie(c.cookie)
	req.Header.Set("Origin", agentOrigin)
	req.Header.Set("Idempotency-Key", "slow-file")
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(w, req)
	if !w.read.IsZero() {
		t.Fatal("extended before auth")
	}
	req.Header.Set("X-CSRF-Token", c.csrf)
	w = &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(w, req)
	if time.Until(w.read) < 85*time.Second || !w.write.After(w.read) {
		t.Fatalf("missing deadlines: %d", w.Code)
	}
}

func TestSlowUploadHTTP(t *testing.T) {
	f, _ := documentFixture(t, nil)
	c := f.login(t, "slow@example.org")
	id := documentAgent(t, f, c, "slow")
	server := httptest.NewUnstartedServer(f.server.Config.Handler)
	server.Config.ReadTimeout = 200 * time.Millisecond
	server.Config.WriteTimeout = 200 * time.Millisecond
	server.Start()
	defer server.Close()
	data := "%PDF-1.7" + strings.Repeat("x", int(service.DocumentUploadLimit)-13) + "%%EOF"
	body, ct := documentMultipart(t, "large.pdf", "application/pdf", []byte(data))
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close() }()
	req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/api/v1/agents/"+id+"/documents/upload", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(c.cookie)
	req.Header.Set("X-CSRF-Token", c.csrf)
	req.Header.Set("Origin", agentOrigin)
	req.Header.Set("Idempotency-Key", "slow-pdf")
	req.Header.Set("Content-Type", ct)
	go func() {
		_, err := io.WriteString(writer, body[:512])
		if err == nil {
			time.Sleep(350 * time.Millisecond)
			_, err = io.WriteString(writer, body[512:])
		}
		_ = writer.CloseWithError(err)
	}()
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != 202 {
		t.Fatal(res.StatusCode)
	}
}

func TestInstallationUploadTimeoutSQL(t *testing.T) {
	f := newAgentFixture(t)
	c := f.login(t, "timeout@example.org")
	id := documentAgent(t, f, c, "timeout")
	docs := service.NewDocuments(f.pool, repository.NewDocumentUploads(f.pool), &documentTestStorage{}, f.store, f.audit, agentCursorKey)
	h := NewDocumentHandler(f.auth, docs, agentOrigin)
	req := httptest.NewRequest("POST", "/api/v1/agents/"+id+"/documents/upload", iotest.ErrReader(os.ErrDeadlineExceeded))
	req.AddCookie(c.cookie)
	req.Header.Set("Origin", agentOrigin)
	req.Header.Set("Idempotency-Key", "slow-file")
	req.Header.Set("X-CSRF-Token", c.csrf)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 408 {
		t.Fatalf("timeout returned %d", w.Code)
	}
}
