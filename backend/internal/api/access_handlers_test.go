package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type accessFilterMemoryStore struct {
	accessLogMemoryStore
	lastFilter storage.AccessLogFilter
}

func (s *accessFilterMemoryStore) List(_ context.Context, filter storage.AccessLogFilter) (storage.AccessLogPage, error) {
	s.mu.Lock()
	s.lastFilter = filter
	s.mu.Unlock()
	return s.accessLogMemoryStore.List(context.Background(), filter)
}

func TestAccessHandlersRequireCompletePolicyAndPersistAfterValidation(t *testing.T) {
	settingsStore := &frameMemoryStore{}
	logs := &accessLogMemoryStore{}
	s := newAccessSecurity(settingsStore, logs, nil, nil)
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	registerAccessSettings(r.Group("/api"), s)
	defer s.Close(context.Background())

	partial := `{"logging_enabled":true}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/access-settings", strings.NewReader(partial))
	req.Host = "admin.example.com"
	req.RemoteAddr = "203.0.113.10:1234"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("partial policy status = %d, body = %s", w.Code, w.Body.String())
	}
	if settingsStore.found {
		t.Fatal("partial policy was persisted")
	}

	settings := defaultAccessSettings()
	settings.RecordPublic = true
	settings.DomainAllowlist = []string{"admin.example.com"}
	body, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/access-settings", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Host = "admin.example.com:8443"
	req.RemoteAddr = "203.0.113.10:1234"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("complete policy status = %d, body = %s", w.Code, w.Body.String())
	}
	if !settingsStore.found || !strings.Contains(settingsStore.value, `"record_public":true`) {
		t.Fatalf("complete policy was not persisted: found=%v value=%s", settingsStore.found, settingsStore.value)
	}
	cfg, invalid := s.policy.snapshot()
	if invalid || !cfg.settings.RecordPublic || len(cfg.settings.DomainAllowlist) != 1 || cfg.settings.DomainAllowlist[0] != "admin.example.com" {
		t.Fatalf("published policy = %#v invalid=%v", cfg.settings, invalid)
	}
}

func TestAccessHandlersRejectSelfLockAndValidateLogFilters(t *testing.T) {
	settingsStore := &frameMemoryStore{}
	logs := &accessFilterMemoryStore{}
	s := newAccessSecurity(settingsStore, logs, nil, nil)
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	registerAccessSettings(r.Group("/api"), s)
	defer s.Close(context.Background())

	settings := defaultAccessSettings()
	settings.IPAllowlist = []string{"203.0.113.10"}
	body, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/access-settings", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Host = "admin.example.com"
	req.RemoteAddr = "203.0.113.11:1234"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || settingsStore.found {
		t.Fatalf("self-lock status=%d found=%v body=%s", w.Code, settingsStore.found, w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/access-logs?scope=admin&kind=api&outcome=unauthorized&source=http&ip=::ffff:203.0.113.10&fingerprint="+strings.Repeat("A", 64)+"&q=login&page=2&page_size=50&from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid filter status=%d body=%s", w.Code, w.Body.String())
	}
	filter := logs.lastFilter
	if filter.Scope != "admin" || filter.Kind != "api" || filter.Outcome != "unauthorized" || filter.Source != "http" || filter.IP != "203.0.113.10" || filter.Fingerprint != strings.Repeat("a", 64) || filter.Search != "login" || filter.Page != 2 || filter.PageSize != 50 || filter.From == nil || filter.To == nil || filter.ToExclusive {
		t.Fatalf("parsed custom inclusive filter = %#v", filter)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/access-logs?range=yesterday", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("yesterday filter status=%d body=%s", w.Code, w.Body.String())
	}
	filter = logs.lastFilter
	if filter.From == nil || filter.To == nil || filter.From.Hour() != 0 || filter.From.Minute() != 0 || filter.From.Second() != 0 || filter.From.Nanosecond() != 0 || filter.To.Hour() != 0 || filter.To.Minute() != 0 || filter.To.Second() != 0 || filter.To.Nanosecond() != 0 || !filter.From.AddDate(0, 0, 1).Equal(*filter.To) || !filter.ToExclusive {
		t.Fatalf("yesterday filter = %#v, want consecutive local midnights with an exclusive end", filter)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/access-logs?fingerprint=not-a-fingerprint", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid filter status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestAccessWarningsExposeWindowThresholdAndRecentFindings(t *testing.T) {
	logs := &accessLogMemoryStore{}
	s := newAccessSecurity(nil, logs, nil, nil)
	r := gin.New()
	registerAccessSettings(r.Group("/api"), s)
	defer s.Close(context.Background())

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/access-warnings", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("warning response status=%d body=%s", w.Code, w.Body.String())
	}
	var response struct {
		Data accessWarningsView `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.Threshold != accessWarningThreshold || response.Data.WindowSeconds != int(accessWarningWindow.Seconds()) || response.Data.GeneratedAt.IsZero() || response.Data.Warnings == nil {
		t.Fatalf("warning response metadata = %#v", response.Data)
	}
}

func TestAccessEventsReplaceServerAuditWithBoundedBrowserPageEvent(t *testing.T) {
	logs := &accessLogMemoryStore{batches: make(chan []storage.AccessLog, 2)}
	s := newAccessSecurity(nil, logs, nil, nil)
	r := newAccessAuditTestEngine(s)
	registerAccessEvents(r, s)
	defer s.Close(context.Background())

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/access-events", strings.NewReader(`{"path":"/login","page_type":"login"}`))
	req.Host = "admin.example.com"
	req.RemoteAddr = "203.0.113.10:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("event status=%d body=%s", w.Code, w.Body.String())
	}
	record := waitAccessBatch(t, logs.batches)[0]
	if record.Path != "/login" || record.Scope != "admin" || record.Kind != "login_page" || record.Source != "browser" {
		t.Fatalf("browser event record = %#v", record)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/public/access-events", strings.NewReader(`{"path":"/public/help/1?secret=1","page_type":"public"}`))
	req.Host = "admin.example.com"
	req.RemoteAddr = "203.0.113.10:1234"
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("query event status=%d body=%s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/access-events", strings.NewReader(`{"path":"/login","page_type":"login"}`))
	req.Host = "admin.example.com"
	req.RemoteAddr = "203.0.113.10:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://other.example")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site event status=%d body=%s", w.Code, w.Body.String())
	}
}
