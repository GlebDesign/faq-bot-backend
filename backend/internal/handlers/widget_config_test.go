package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/jsonobject"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/service"
)

func TestDecodeWidgetConfigRejectsDuplicateUnknownAndNullFields(t *testing.T) {
	raw, err := json.Marshal(service.DefaultWidgetConfig())
	if err != nil {
		t.Fatal(err)
	}
	valid := string(raw)
	cases := []string{
		strings.Replace(valid, `"name":`, `"Name":`, 1),
		strings.Replace(valid, `"avatar_asset_id":null`, `"extra":null`, 1),
		strings.Replace(valid, `"Помощник"`, `"\ud800"`, 1),
		valid + "{}",
		valid + strings.Repeat(" ", 16384),
		strings.TrimSuffix(valid, "}") + `,"name":"Дубликат"}`,
		strings.TrimSuffix(valid, "}") + `,"html":"<b>"}`,
		strings.TrimSuffix(valid, "}") + `,"custom_css":"body{}"}`,
		strings.TrimSuffix(valid, "}") + `,"avatar_url":"https://example.test/a.png"}`,
		strings.Replace(valid, `"radius":16`, `"radius":null`, 1),
	}
	for i, body := range cases {
		req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if _, err := decodeWidgetConfig(httptest.NewRecorder(), req); err == nil {
			t.Fatalf("case %d accepted invalid config", i)
		}
	}
	invalidUTF8 := strings.Replace(valid, `"name":"Помощник"`, `"name":"Пом`+string([]byte{0xff})+`ощник"`, 1)
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(invalidUTF8))
	req.Header.Set("Content-Type", "application/json")
	if _, err := decodeWidgetConfig(httptest.NewRecorder(), req); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func TestParseWidgetConfigRevisionMatchesIfMatchContract(t *testing.T) {
	for _, value := range []string{`"1"`, `"23"`} {
		if revision, ok := parseRevision(value); !ok || revision < 1 {
			t.Fatalf("parseRevision(%q) = %d, %v", value, revision, ok)
		}
	}
	for _, value := range []string{`"0"`, `"01"`, `1`, `"+1"`, `" 1"`, `"1234567890123456789012345678"`} {
		if _, ok := parseRevision(value); ok {
			t.Fatalf("parseRevision(%q) accepted invalid revision", value)
		}
	}
}

func TestWidgetConfigHTTPRevisionReplayAndIsolationSQL(t *testing.T) {
	f := newAgentFixture(t)
	owner := f.login(t, "widget-owner@example.org")
	other := f.login(t, "widget-other@example.org")
	created := f.request(t, owner, "POST", "/api/v1/agents", agentBody, "widget-agent", "", nil)
	expectAgentStatus(t, created, 201)
	agent := decodeAgentResponse[models.Agent](t, created)
	secondCreated := f.request(t, owner, "POST", "/api/v1/agents", agentBody, "widget-agent-two", "", nil)
	secondAgent := decodeAgentResponse[models.Agent](t, secondCreated)
	path := "/api/v1/agents/" + agent.ID + "/widget-settings"
	read := f.request(t, owner, "GET", path, "", "", "", nil)
	expectAgentStatus(t, read, 200)
	settings := decodeAgentResponse[models.WidgetSettings](t, read)
	if settings.ConfigRevision != 1 || settings.PublishedConfigRevision != 0 || settings.Draft != service.DefaultWidgetConfig() || read.header.Get("ETag") != `"1"` {
		t.Fatal("unexpected initial settings")
	}
	config := service.DefaultWidgetConfig()
	config.Name = "Чат <компании> & Co"
	avatar := "avatar_1"
	config.AvatarAssetID = &avatar
	body, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	update := f.request(t, owner, "PATCH", path, string(body), "widget-update", `"1"`, map[string]string{"X-Request-ID": "_widget-update"})
	expectAgentStatus(t, update, 200)
	updated := decodeAgentResponse[models.WidgetSettings](t, update)
	if updated.ConfigRevision != 2 || updated.PublishedConfigRevision != 0 || updated.Draft.Name != config.Name {
		t.Fatal("draft patch did not update only draft")
	}
	checkOperation := func(key, wantHash string) string {
		t.Helper()
		keyHash := sha256.Sum256([]byte(key))
		var operationID, payloadHash string
		err := f.pool.QueryRow(`SELECT id, encode(payload_hash, 'hex') FROM agent_operations
			WHERE account_id=$1 AND actor_id=$2 AND operation='widget_settings' AND resource=$3 AND key_hash=$4`,
			owner.identity.AccountID, owner.identity.UserID, agent.ID, keyHash[:]).Scan(&operationID, &payloadHash)
		if err != nil {
			t.Fatal(db.WrapError("read widget operation hash", err))
		}
		if payloadHash != wantHash {
			t.Fatal("widget settings no longer match previously stored idempotency hashes")
		}
		return operationID
	}
	operationID := checkOperation("widget-update", "5911c01528f03d7a49fdf6c6ad8ed83819bf2f1dc098fe4ae088bef5b6bdedcc")
	auditKey := sha256.Sum256([]byte(strings.Join([]string{operationID, "widget.settings_updated", "tenant", owner.identity.AccountID}, "\x00")))
	var auditCount int
	if err := f.pool.QueryRow(`SELECT count(*) FROM audit_events WHERE event_key=$1`, hex.EncodeToString(auditKey[:])).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Fatal("widget audit does not use agent operation ID")
	}
	var auditRequestID string
	if err := f.pool.QueryRow(`SELECT request_id FROM audit_events WHERE event_key=$1`, hex.EncodeToString(auditKey[:])).Scan(&auditRequestID); err != nil {
		t.Fatal(err)
	}
	if auditRequestID != operationID || update.header.Get("X-Request-ID") != "_widget-update" {
		t.Fatal("HTTP request ID or server audit operation ID was lost")
	}
	replay := f.request(t, owner, "PATCH", path, string(body), "widget-update", `"1"`, nil)
	expectAgentStatus(t, replay, 200)
	if string(replay.body) != string(update.body) {
		t.Fatal("idempotent replay changed response")
	}
	foreign := f.request(t, other, "GET", path, "", "", "", nil)
	expectAgentStatus(t, foreign, 404)
	stale := f.request(t, owner, "PATCH", path, string(body), "widget-stale", `"1"`, nil)
	expectAgentStatus(t, stale, 412)
	noOp := f.request(t, owner, "PATCH", path, string(body), "widget-noop", `"2"`, nil)
	expectAgentStatus(t, noOp, 200)
	if decodeAgentResponse[models.WidgetSettings](t, noOp).ConfigRevision != 2 {
		t.Fatal("no-op incremented config revision")
	}
	if err := f.pool.QueryRow(`SELECT published_config_revision FROM agents WHERE id=$1`, agent.ID).Scan(&settings.PublishedConfigRevision); err != nil {
		t.Fatal(err)
	}
	if settings.PublishedConfigRevision != 0 {
		t.Fatal("draft mutation changed published revision")
	}
	secondSettings := f.request(t, owner, "GET", "/api/v1/agents/"+secondAgent.ID+"/widget-settings", "", "", "", nil)
	if decoded := decodeAgentResponse[models.WidgetSettings](t, secondSettings); decoded.ConfigRevision != 1 || decoded.Draft != service.DefaultWidgetConfig() {
		t.Fatal("settings leaked between agents in one account")
	}
	if _, err := f.pool.Exec(`UPDATE account_members SET role='admin' WHERE user_id=$1 AND account_id=$2`, owner.identity.UserID, owner.identity.AccountID); err != nil {
		t.Fatal(err)
	}
	expectAgentStatus(t, f.request(t, owner, "GET", path, "", "", "", nil), 200)

	config.Name = "Сброс проверен"
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for i, key := range []string{"widget-race-a", "widget-race-b"} {
		wg.Add(1)
		go func(i int, key string) {
			defer wg.Done()
			candidate := config
			if i == 1 {
				candidate.Name = "Параллельное изменение"
			}
			payload, _ := json.Marshal(candidate)
			response, err := f.doRequest(context.Background(), owner, "PATCH", path, string(payload), key, `"2"`, nil)
			if err != nil {
				results <- 500
				return
			}
			results <- response.status
		}(i, key)
	}
	wg.Wait()
	close(results)
	counts := map[int]int{}
	for status := range results {
		counts[status]++
	}
	if counts[200] != 1 || counts[412] != 1 {
		t.Fatalf("CAS statuses=%v", counts)
	}
	reset := f.request(t, owner, "POST", path+"/reset", "", "widget-reset", `"3"`, nil)
	expectAgentStatus(t, reset, 200)
	checkOperation("widget-reset", "4171d2c390677d9efc4f6ac38911e03adb329e6879ec647957f345812fd3145d")
	resetSettings := decodeAgentResponse[models.WidgetSettings](t, reset)
	if resetSettings.ConfigRevision != 4 || resetSettings.Draft != service.DefaultWidgetConfig() || resetSettings.PublishedConfigRevision != 0 {
		t.Fatal("reset changed unexpected settings")
	}
	resetReplay := f.request(t, owner, "POST", path+"/reset", "", "widget-reset", `"3"`, nil)
	expectAgentStatus(t, resetReplay, 200)
	if string(resetReplay.body) != string(reset.body) {
		t.Fatal("reset replay changed original response")
	}
	staleReset := f.request(t, owner, "POST", path+"/reset", "", "widget-stale-reset", `"3"`, nil)
	expectAgentStatus(t, staleReset, 412)
	var published string
	if err := f.pool.QueryRow(`SELECT published::text FROM widget_configs WHERE agent_id=$1`, agent.ID).Scan(&published); err != nil {
		t.Fatal(err)
	}
	if published != "{}" {
		t.Fatalf("published snapshot changed: %s", published)
	}
	deleted := f.request(t, owner, "DELETE", "/api/v1/agents/"+agent.ID, "", "widget-delete-agent", "", nil)
	expectAgentStatus(t, deleted, 202)
	expectAgentStatus(t, f.request(t, owner, "GET", path, "", "", "", nil), 404)
	expectAgentStatus(t, f.request(t, owner, "POST", path+"/reset", "", "widget-reset-tombstone", `"4"`, nil), 404)
}

func TestWidgetConfigStorageFailureRollsBackSQL(t *testing.T) {
	f := newAgentFixture(t)
	owner := f.login(t, "widget-storage-owner@example.org")
	created := f.request(t, owner, "POST", "/api/v1/agents", agentBody, "widget-storage-agent", "", nil)
	agent := decodeAgentResponse[models.Agent](t, created)
	_, err := f.pool.Exec(`CREATE FUNCTION fail_widget_config_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected storage failure'; END $$; CREATE TRIGGER fail_widget_config_update BEFORE UPDATE ON widget_configs FOR EACH ROW EXECUTE FUNCTION fail_widget_config_update()`)
	if err != nil {
		t.Fatal(err)
	}
	config := service.DefaultWidgetConfig()
	config.Name = "Не должно сохраниться"
	body, _ := json.Marshal(config)
	response := f.request(t, owner, "PATCH", "/api/v1/agents/"+agent.ID+"/widget-settings", string(body), "widget-storage-failure", `"1"`, nil)
	expectAgentStatus(t, response, 500)
	var revision int64
	if err := f.pool.QueryRow(`SELECT config_revision FROM agents WHERE id=$1`, agent.ID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	var operations int
	if err := f.pool.QueryRow(`SELECT count(*) FROM agent_operations WHERE resource=$1 AND operation='widget_settings'`, agent.ID).Scan(&operations); err != nil {
		t.Fatal(err)
	}
	if revision != 1 || operations != 0 {
		t.Fatal("storage failure committed revision or idempotency record")
	}
}

type failingWidgetAudit struct{}

func (failingWidgetAudit) WriteInTx(context.Context, *sql.Tx, models.AuditActor, models.AuditEvent) error {
	return errors.New("audit unavailable")
}

func TestWidgetConfigAuditFailureRollsBackSQL(t *testing.T) {
	f := newAgentFixture(t)
	owner := f.login(t, "widget-audit-owner@example.org")
	created := f.request(t, owner, "POST", "/api/v1/agents", agentBody, "widget-audit-agent", "", nil)
	agent := decodeAgentResponse[models.Agent](t, created)
	path := "/api/v1/agents/" + agent.ID + "/widget-settings"
	store := repository.NewWidgetConfigs(f.pool)
	handler := NewHandler(&Health{}, NewAuthHandler(f.auth, agentOrigin, true), NewWidgetConfigHandler(f.auth, service.NewWidgetConfigs(f.pool, store, f.store, failingWidgetAudit{}), agentOrigin))
	server := httptest.NewServer(handler)
	defer server.Close()
	original := f.server
	f.server = server
	defer func() { f.server = original }()
	config := service.DefaultWidgetConfig()
	config.Name = "Не должно сохраниться"
	body, _ := json.Marshal(config)
	response := f.request(t, owner, "PATCH", path, string(body), "widget-audit-failure", `"1"`, nil)
	expectAgentStatus(t, response, 500)
	read := f.request(t, owner, "GET", path, "", "", "", nil)
	settings := decodeAgentResponse[models.WidgetSettings](t, read)
	if settings.ConfigRevision != 1 || settings.Draft != service.DefaultWidgetConfig() {
		t.Fatal("audit failure committed widget config")
	}
	var operations int
	if err := f.pool.QueryRow(`SELECT count(*) FROM agent_operations WHERE resource=$1 AND operation='widget_settings'`, agent.ID).Scan(&operations); err != nil {
		t.Fatal(err)
	}
	if operations != 0 {
		t.Fatal("audit failure committed idempotency record")
	}
}

func TestUnknownWidgetFieldStopsBeforeValue(t *testing.T) {
	dec := json.NewDecoder(strings.NewReader(`{"extra":"` + strings.Repeat("x", 16000) + `"}`))
	if jsonobject.Decode(dec, "name") != nil || dec.InputOffset() > int64(len(`{"extra"`)) {
		t.Fatal("unknown field value was decoded")
	}
}
