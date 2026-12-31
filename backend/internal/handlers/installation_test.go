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

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

func TestInstallationSQL(t *testing.T) {
	f := newAgentFixture(t)
	owner := f.login(t, "install@example.org")
	other := f.login(t, "other@example.org")
	id := documentAgent(t, f, owner, "installation")
	const settings = "/api/v1/account/settings"
	path := "/api/v1/agents/" + id + "/origins"
	const company = `{"company_name":"Аромат"}`
	const site = `{"origin":"https://shop.example"}`
	call := func(c agentClient, m, p, b string, status int) string {
		r := f.request(t, c, m, p, b, "", "", nil)
		expectAgentStatus(t, r, status)
		return strings.TrimSpace(string(r.body))
	}
	call(agentClient{}, "GET", settings, "", 401)
	bad := owner
	bad.csrf = "no"
	call(bad, "PATCH", settings, company, 403)
	call(owner, "PATCH", settings, `{"company_name":" "}`, 400)
	call(owner, "PATCH", settings, company, 200)
	if call(owner, "GET", settings, "", 200) != company {
		t.Fatal("company not saved")
	}
	call(other, "POST", path, site, 404)
	call(other, "GET", path, "", 404)
	for _, origin := range []string{"http://shop.example", "https://*.example", "https://user@site", "https://site:99999", "https://site/", "https://site#", "https://a..b", "https://site:443", "https://127.1", "https://[::ffff:192.0.2.1]", "https://a%20b"} {
		call(owner, "POST", path, `{"origin":"`+origin+`"}`, 400)
	}
	for range 2 {
		call(owner, "POST", path, site, 200)
	}
	if call(owner, "GET", path, "", 200) != `{"origins":["https://shop.example"]}` {
		t.Fatal("origin missing")
	}
	if f.count(t, "audit_events") != 3 {
		t.Fatal("unexpected audit count")
	}
	call(owner, "DELETE", path, site, 200)
	if call(owner, "GET", path, "", 200) != `{"origins":[]}` {
		t.Fatal("origin not removed")
	}
	call(owner, "POST", path, `{"origin":"http://127.0.0.1:5173"}`, 200)
}

func TestPlatformInboxSQL(t *testing.T) {
	f := newAgentFixture(t)
	seedPackages(t, f)
	user := f.login(t, "user@example.org")
	op := f.login(t, "operator@example.org")
	const p = "/api/v1/platform/package-requests"
	const s = "/api/v1/platform/support/tickets"
	get := func(path string, status int) agentResponse {
		r := f.request(t, op, "GET", path, "", "", "", nil)
		expectAgentStatus(t, r, status)
		return r
	}
	get(p, 403)
	packageExec(t, f, "INSERT INTO platform_package_managers(user_id) VALUES($1)", op.identity.UserID)
	get(s, 403)
	if r := decodeAgentResponse[models.PlatformPermissions](t, get(platformPermissions, 200)); !r.Packages || r.Support {
		t.Fatal("incorrect package permissions")
	}
	for _, key := range []string{"a", "b"} {
		expectAgentStatus(t, f.request(t, user, "POST", requestsRoute, packageBody, key, "", nil), 201)
	}
	type page struct {
		Items []struct{ ID string }
		Next  string `json:"next_cursor"`
	}
	first := decodeAgentResponse[page](t, get(p+"?limit=1&status=pending", 200))
	if len(first.Items) != 1 || first.Next == "" {
		t.Fatal("missing page")
	}
	second := decodeAgentResponse[page](t, get(p+"?status=pending&cursor="+first.Next, 200))
	if len(second.Items) != 1 || first.Items[0] == second.Items[0] {
		t.Fatal("bad cursor")
	}
	get(p+"?cursor="+first.Next, 400)
	get(p+"?status=open", 400)
	get(p+"?limit=101", 400)
	if len(decodeAgentResponse[page](t, get(p+"?id="+first.Items[0].ID, 200)).Items) != 1 {
		t.Fatal("id filter")
	}
	packageExec(t, f, "INSERT INTO platform_support_operators(user_id) VALUES($1)", op.identity.UserID)
	expectAgentStatus(t, f.request(t, user, "POST", supportTicketsPath, supportCreateBody, "support", "", nil), 201)
	pageSupport := decodeAgentResponse[models.PlatformPage](t, get(s+"?status=open", 200))
	if len(pageSupport.Items) != 1 || pageSupport.Items[0].Description != supportDescription || pageSupport.Items[0].AccountID != user.identity.AccountID {
		t.Fatal("missing ticket details")
	}
	expectAgentStatus(t, f.request(t, op, "PATCH", s+"/"+pageSupport.Items[0].ID, `{"status":"in_progress"}`, "change", "", nil), 200)
	if len(decodeAgentResponse[page](t, get(s+"?status=open", 200)).Items) != 0 || len(decodeAgentResponse[page](t, get(s+"?status=in_progress", 200)).Items) != 1 {
		t.Fatal("stale ticket status")
	}
	get(s+"?status=resolved&status=open", 400)
	roles := decodeAgentResponse[models.PlatformPermissions](t, get("/api/v1/platform/permissions", 200))
	if !roles.Packages || !roles.Support {
		t.Fatal("unexpected permissions")
	}
	packageExec(t, f, "DELETE FROM platform_package_managers WHERE user_id=$1", op.identity.UserID)
	get(p, 403)
	if r := decodeAgentResponse[models.PlatformPermissions](t, get(platformPermissions, 200)); r.Packages || !r.Support {
		t.Fatal("incorrect support permissions")
	}
}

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

func TestInstallationEmbedSQL(t *testing.T) {
	f := newAgentFixture(t)
	c := f.login(t, "embed@example.org")
	id := documentAgent(t, f, c, "embed")
	path := "/api/v1/agents/" + id
	packageExec(t, f, "UPDATE agents SET knowledge_revision=1,active_knowledge_revision=1 WHERE id=$1", id)
	r := f.request(t, c, "POST", path+"/publish", `{"knowledge_revision":1,"config_revision":1,"public_sources_enabled":true}`, "publish", "", nil)
	expectAgentStatus(t, r, 200)
	public := decodeAgentResponse[models.Agent](t, r).PublicID
	site := `{"origin":"` + testWidgetOrigin + `"}`
	expectAgentStatus(t, f.request(t, c, "PATCH", "/api/v1/account/settings", `{"company_name":"Аромат"}`, "", "", nil), 200)
	expectAgentStatus(t, f.request(t, c, "POST", path+"/origins", site, "", "", nil), 200)
	const tickets = "/api/v1/widget/embed-tickets"
	const exchange = "/api/v1/widget/embed-sessions"
	post := func(p, body, origin string, status int) agentResponse {
		t.Helper()
		res := f.request(t, agentClient{}, "POST", p, body, "", "", map[string]string{"Origin": origin})
		expectAgentStatus(t, res, status)
		return res
	}
	body := `{"agent_public_id":"` + public + `"}`
	post(tickets, body, "https://other.example", 403)
	ticket := func() string {
		result := post(tickets, body, testWidgetOrigin, 201)
		if result.header.Get("Access-Control-Allow-Origin") != testWidgetOrigin {
			t.Fatal("missing CORS")
		}
		token := decodeAgentResponse[struct{ Ticket string }](t, result).Ticket
		return `{"agent_public_id":"` + public + `","parent_origin":"` + testWidgetOrigin + `","ticket":"` + token + `"}`
	}
	expired := ticket()
	packageExec(t, f, "UPDATE widget_embed_tickets SET expires_at=now()-interval '1 minute'")
	post(exchange, expired, agentOrigin, 403)
	if err := repository.NewWidgetSessions(f.pool).PurgeExpired(t.Context()); err != nil || f.count(t, "widget_embed_tickets") != 0 {
		t.Fatal("ticket purge failed", err)
	}
	expectAgentStatus(t, f.request(t, c, "POST", path+"/origins", `{"origin":"https://other.example"}`, "", "", nil), 200)
	otherID := documentAgent(t, f, c, "other-embed")
	otherPath := "/api/v1/agents/" + otherID
	packageExec(t, f, "UPDATE agents SET knowledge_revision=1,active_knowledge_revision=1 WHERE id=$1", otherID)
	other := f.request(t, c, "POST", otherPath+"/publish", `{"knowledge_revision":1,"config_revision":1,"public_sources_enabled":true}`, "publish-other", "", nil)
	expectAgentStatus(t, other, 200)
	expectAgentStatus(t, f.request(t, c, "POST", otherPath+"/origins", site, "", "", nil), 200)
	value := ticket()
	post(exchange, strings.Replace(value, public, decodeAgentResponse[models.Agent](t, other).PublicID, 1), agentOrigin, 403)
	post(exchange, value, testWidgetOrigin, 403)
	post(exchange, strings.Replace(value, testWidgetOrigin, "https://other.example", 1), agentOrigin, 403)
	session := decodeAgentResponse[dto.WidgetSession](t, post(exchange, value, agentOrigin, 201))
	post(exchange, value, agentOrigin, 403)
	read := func(origin string, status int) {
		expectAgentStatus(t, f.request(t, agentClient{}, "GET", widgetMessagesPath, "", "", "", map[string]string{"Origin": origin, "Authorization": "Bearer " + session.SessionToken}), status)
	}
	read(agentOrigin, 200)
	read(testWidgetOrigin, 403)
	expectAgentStatus(t, f.request(t, c, "PATCH", "/api/v1/account/settings", `{"company_name":"Новое имя"}`, "", "", nil), 200)
	read(agentOrigin, 401)
	session = decodeAgentResponse[dto.WidgetSession](t, post(exchange, ticket(), agentOrigin, 201))
	if !strings.Contains(session.ConsentText, "Новое имя") {
		t.Fatal("stale consent")
	}
	value = ticket()
	expectAgentStatus(t, f.request(t, c, "DELETE", path+"/origins", site, "", "", nil), 200)
	read(agentOrigin, 401)
	post(exchange, value, agentOrigin, 403)
	expectAgentStatus(t, f.request(t, c, "POST", path+"/origins", site, "", "", nil), 200)
	post(exchange, value, agentOrigin, 403)
	concurrent := ticket()
	results := make(chan int, 2)
	for range 2 {
		go func() {
			res, err := f.doRequest(t.Context(), agentClient{}, "POST", exchange, concurrent, "", "", nil)
			if err != nil {
				results <- 0
				return
			}
			results <- res.status
		}()
	}
	a, b := <-results, <-results
	if min(a, b) != 201 || max(a, b) != 403 {
		t.Fatalf("concurrent exchange %d %d", a, b)
	}
}

func TestInstallationRateLimitSQL(t *testing.T) {
	f := newAgentFixture(t)
	for _, path := range []string{"/api/v1/widget/embed-tickets", "/api/v1/widget/embed-sessions", widgetSessionsPath} {
		for range 60 {
			expectAgentStatus(t, f.request(t, agentClient{}, "POST", path, "{}", "", "", nil), 400)
		}
		r := f.request(t, agentClient{}, "POST", path, "{}", "", "", nil)
		expectAgentStatus(t, r, 429)
		if r.header.Get("Retry-After") == "" {
			t.Fatal("missing retry")
		}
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
