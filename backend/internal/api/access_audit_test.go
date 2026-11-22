package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/auth"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

type accessLogMemoryStore struct {
	mu      sync.Mutex
	records []storage.AccessLog
	batches chan []storage.AccessLog
}

func (s *accessLogMemoryStore) Insert(_ context.Context, records []storage.AccessLog) error {
	copyRecords := append([]storage.AccessLog(nil), records...)
	s.mu.Lock()
	s.records = append(s.records, copyRecords...)
	s.mu.Unlock()
	if s.batches != nil {
		s.batches <- copyRecords
	}
	return nil
}

func (s *accessLogMemoryStore) List(_ context.Context, _ storage.AccessLogFilter) (storage.AccessLogPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return storage.AccessLogPage{Items: append([]storage.AccessLog(nil), s.records...), Total: int64(len(s.records))}, nil
}

func (s *accessLogMemoryStore) RecentWarnings(context.Context, time.Time, int64, int) ([]storage.AccessWarning, error) {
	return []storage.AccessWarning{}, nil
}

func (s *accessLogMemoryStore) Prune(context.Context, int, int) error { return nil }

func waitAccessBatch(t *testing.T, batches <-chan []storage.AccessLog) []storage.AccessLog {
	t.Helper()
	select {
	case records := <-batches:
		return records
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for access log batch")
		return nil
	}
}

func newAccessAuditTestEngine(s *AccessSecurity) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	r.Use(s.middleware())
	return r
}

func requestWithSource(method, target, host, remote, userAgent string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	req.RemoteAddr = remote
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", "zh-CN")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Referer", "https://evil.example/from?secret=1")
	req.Header.Set("X-GatewayOps-Fingerprint", strings.Repeat("A", 64))
	req.Header.Set("X-GatewayOps-Timezone", "Asia/Shanghai")
	req.Header.Set("X-GatewayOps-Screen", "1920x1080@1")
	return req
}

func TestAccessAuditRecordsMetadataWithoutSensitiveRequestParts(t *testing.T) {
	store := &accessLogMemoryStore{batches: make(chan []storage.AccessLog, 2)}
	s := newAccessSecurity(nil, store, nil, nil)
	r := newAccessAuditTestEngine(s)
	r.GET("/api/private", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })

	req := requestWithSource(http.MethodGet, "/api/private?token=do-not-store&password=secret", "Admin.Example.COM:8443", "198.51.100.9:4321", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit Chrome/120.0")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	record := waitAccessBatch(t, store.batches)[0]
	if record.Path != "/api/private" || strings.Contains(record.Path, "token") || strings.Contains(record.Path, "password") {
		t.Fatalf("sensitive URL data persisted: %#v", record.Path)
	}
	if record.ClientIP != "198.51.100.9" || record.PeerIP != "198.51.100.9" || record.Domain != "admin.example.com" {
		t.Fatalf("source metadata = %#v", record)
	}
	if record.Outcome != "allowed" || record.Scope != "admin" || record.Kind != "api" || record.StatusCode != http.StatusOK {
		t.Fatalf("classification/outcome = %#v", record)
	}
	if record.Fingerprint != strings.Repeat("a", 64) || record.FingerprintSource != "browser" || record.Browser != "Chrome" || record.OS != "Linux" || record.Device != "desktop" {
		t.Fatalf("device metadata = %#v", record)
	}
	if record.OriginDomain != "evil.example" || record.RefererDomain != "evil.example" || record.Timezone != "Asia/Shanghai" || record.Screen != "1920x1080@1" {
		t.Fatalf("safe header metadata = %#v", record)
	}
	if record.UserAgent == "" || strings.Contains(record.UserAgent, "token") || strings.Contains(record.UserAgent, "password") {
		t.Fatalf("unexpected user agent data = %q", record.UserAgent)
	}

	_ = s.Close(context.Background())
}

func TestAccessAuditBlocksBeforeHandlerAndAlwaysRecordsBlockedAttempt(t *testing.T) {
	settings := defaultAccessSettings()
	settings.IPBlocklist = []string{"198.51.100.7"}
	settings.DomainBlocklist = []string{"blocked.example.com"}
	policyStore := &frameMemoryStore{}
	if err := (&accessPolicy{store: policyStore}).save(settings, "198.51.100.1", "admin.example.com"); err != nil {
		t.Fatal(err)
	}
	store := &accessLogMemoryStore{batches: make(chan []storage.AccessLog, 2)}
	s := newAccessSecurity(policyStore, store, nil, nil)
	r := newAccessAuditTestEngine(s)
	handlerRan := false
	r.GET("/api/private", func(c *gin.Context) { handlerRan = true; c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, requestWithSource(http.MethodGet, "/api/private?secret=1", "admin.example.com", "198.51.100.7:1234", "curl/8.0"))
	if w.Code != http.StatusForbidden || handlerRan || !strings.Contains(w.Body.String(), "access_denied") {
		t.Fatalf("blocked request status=%d ran=%v body=%s", w.Code, handlerRan, w.Body.String())
	}
	record := waitAccessBatch(t, store.batches)[0]
	if record.BlockReason != "ip_blocklist" || record.MatchedRule != "198.51.100.7" || record.Outcome != "blocked" || record.StatusCode != http.StatusForbidden {
		t.Fatalf("blocked record = %#v", record)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, requestWithSource(http.MethodGet, "/admin", "blocked.example.com", "198.51.100.8:1234", "curl/8.0"))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "访问已被安全策略拒绝") {
		t.Fatalf("blocked page status=%d body=%s", w.Code, w.Body.String())
	}
	record = waitAccessBatch(t, store.batches)[0]
	if record.BlockReason != "domain_blocklist" || record.MatchedRule != "blocked.example.com" || record.Kind != "page" {
		t.Fatalf("blocked page record = %#v", record)
	}
	_ = s.Close(context.Background())
}

func TestAccessAuditLoginRecordsFailuresAndSuccess(t *testing.T) {
	svc, err := auth.New("admin", "correct-password", "audit-test-secret", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := &accessLogMemoryStore{batches: make(chan []storage.AccessLog, 4)}
	s := newAccessSecurity(nil, store, svc, nil)
	r := newAccessAuditTestEngine(s)
	api := r.Group("/api")
	api.Use(svc.Middleware())
	registerAuth(api, &Deps{Auth: svc})

	bad := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"wrong"}`))
	bad.Host = "admin.example.com"
	bad.RemoteAddr = "203.0.113.4:1234"
	bad.Header.Set("Content-Type", "application/json")
	badW := httptest.NewRecorder()
	r.ServeHTTP(badW, bad)
	if badW.Code != http.StatusUnauthorized {
		t.Fatalf("bad login status = %d, body = %s", badW.Code, badW.Body.String())
	}
	badRecord := waitAccessBatch(t, store.batches)[0]
	if badRecord.Kind != "login_attempt" || badRecord.Outcome != "login_failed" || badRecord.AttemptUsername != "admin" || badRecord.AuthStatus != "anonymous" {
		t.Fatalf("bad login record = %#v", badRecord)
	}

	good := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"correct-password"}`))
	good.Host = "admin.example.com"
	good.RemoteAddr = "203.0.113.4:1234"
	good.Header.Set("Content-Type", "application/json")
	goodW := httptest.NewRecorder()
	r.ServeHTTP(goodW, good)
	if goodW.Code != http.StatusOK {
		t.Fatalf("good login status = %d, body = %s", goodW.Code, goodW.Body.String())
	}
	goodRecord := waitAccessBatch(t, store.batches)[0]
	if goodRecord.Kind != "login_attempt" || goodRecord.Outcome != "login_success" || goodRecord.AttemptUsername != "admin" || goodRecord.AuthSubject != "admin" || goodRecord.AuthStatus != "authenticated" {
		t.Fatalf("good login record = %#v", goodRecord)
	}
	if strings.Contains(goodRecord.Path, "correct-password") || goodRecord.UserAgent == "correct-password" {
		t.Fatalf("credential leaked into record = %#v", goodRecord)
	}
	_ = s.Close(context.Background())
}

func TestAccessAuditClassificationAndRecordingPolicy(t *testing.T) {
	cases := []struct {
		path, route, method, scope, kind string
	}{
		{"/api/auth/login", "/api/auth/login", http.MethodPost, "admin", "login_attempt"},
		{"/api/public/help/1", "/api/public/help/1", http.MethodGet, "public", "api"},
		{"/public/help/1", "", http.MethodGet, "public", "page"},
		{"/assets/app.js", "", http.MethodGet, "public", "asset"},
		{"/login", "", http.MethodGet, "admin", "login_page"},
		{"/unknown", "", http.MethodGet, "admin", "page"},
	}
	for _, tc := range cases {
		scope, kind := classifyAccess(tc.path, tc.route, tc.method)
		if scope != tc.scope || kind != tc.kind {
			t.Errorf("classify(%q) = %s/%s, want %s/%s", tc.path, scope, kind, tc.scope, tc.kind)
		}
	}
	settings := defaultAccessSettings()
	settings.RecordPublic = false
	if shouldRecordAccess(settings, storage.AccessLog{Scope: "public", Kind: "page", Path: "/public/help/1"}) {
		t.Fatal("public access was recorded while record_public is disabled")
	}
	if !shouldRecordAccess(settings, storage.AccessLog{Scope: "admin", Kind: "page", Path: "/settings"}) {
		t.Fatal("admin access was not recorded")
	}
	if !shouldRecordAccess(AccessSettings{}, storage.AccessLog{Scope: "public", Kind: "page", Path: "/public/help/1", BlockReason: "domain_blocklist"}) {
		t.Fatal("blocked access was hidden when normal logging was disabled")
	}
}

func TestAccessSettingsAndLogsRequireAuthentication(t *testing.T) {
	svc, err := auth.New("admin", "audit-only-test-value", "audit-only-test-signing-secret", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	s := Register(r, &Deps{Auth: svc})
	defer s.Close(context.Background())
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/access-settings"},
		{http.MethodPut, "/api/access-settings"},
		{http.MethodGet, "/api/access-logs"},
		{http.MethodGet, "/api/access-warnings"},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, requestWithSource(tc.method, tc.path, "admin.example.com", "203.0.113.10:1234", "curl/8.0"))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s status=%d, body=%s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

func TestAccessGateTrustsOnlyConfiguredProxyAndNarrowHealthExemption(t *testing.T) {
	settings := defaultAccessSettings()
	settings.IPAllowlist = []string{"192.0.2.1"}
	policyStore := &frameMemoryStore{}
	if err := (&accessPolicy{store: policyStore}).save(settings, "192.0.2.1", "admin.example.com"); err != nil {
		t.Fatal(err)
	}
	s := newAccessSecurity(policyStore, nil, nil, nil)
	r := newAccessAuditTestEngine(s)
	_ = r.SetTrustedProxies([]string{"10.0.0.1"})
	r.GET("/api/private", func(c *gin.Context) { c.Status(http.StatusOK) })
	for _, tc := range []struct {
		name, peer string
		status     int
	}{
		{"untrusted peer cannot spoof allowlisted source", "198.51.100.20:1234", http.StatusForbidden},
		{"configured proxy resolves allowlisted source", "10.0.0.1:1234", http.StatusOK},
	} {
		w := httptest.NewRecorder()
		req := requestWithSource(http.MethodGet, "/api/private", "admin.example.com", tc.peer, "curl/8.0")
		req.Header.Set("X-Forwarded-For", "192.0.2.1")
		r.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s: status=%d want=%d", tc.name, w.Code, tc.status)
		}
	}

	// An unreadable policy denies even external health requests. Only a direct
	// loopback probe bypasses it, and the exemption never extends to private APIs.
	unavailable := newAccessSecurity(&frameMemoryStore{found: true, value: "{"}, nil, nil, nil)
	health := newAccessAuditTestEngine(unavailable)
	health.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusOK) })
	health.GET("/api/private", func(c *gin.Context) { c.Status(http.StatusOK) })
	for _, tc := range []struct {
		path, peer string
		status     int
	}{
		{"/healthz", "127.0.0.1:1234", http.StatusOK},
		{"/healthz", "[::1]:1234", http.StatusOK},
		{"/healthz", "198.51.100.20:1234", http.StatusForbidden},
		{"/api/private", "127.0.0.1:1234", http.StatusForbidden},
	} {
		w := httptest.NewRecorder()
		health.ServeHTTP(w, requestWithSource(http.MethodGet, tc.path, "admin.example.com", tc.peer, "curl/8.0"))
		if w.Code != tc.status {
			t.Errorf("health exemption %s from %s: status=%d want=%d", tc.path, tc.peer, w.Code, tc.status)
		}
	}
}

func TestAccessAssetExemptionNeverServesManagementSPAFallback(t *testing.T) {
	settings := defaultAccessSettings()
	settings.IPAllowlist = []string{"192.0.2.1"}
	policyStore := &frameMemoryStore{}
	if err := (&accessPolicy{store: policyStore}).save(settings, "192.0.2.1", "admin.example.com"); err != nil {
		t.Fatal(err)
	}
	logs := &accessLogMemoryStore{}
	s := newAccessSecurity(policyStore, logs, nil, nil)
	defer s.Close(context.Background())
	r := newAccessAuditTestEngine(s)
	registerFrontend(r, fstest.MapFS{
		"index.html":    {Data: []byte("management-spa-marker")},
		"assets/app.js": {Data: []byte("console.log('public asset')")},
	})
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/", http.StatusForbidden},
		{"/settings", http.StatusForbidden},
		{"/assets/missing.js", http.StatusNotFound},
		{"/assets/", http.StatusNotFound},
		{"/assets", http.StatusForbidden},
		{"/favicon.ico", http.StatusNotFound},
		{"/robots.txt", http.StatusNotFound},
		{"/manifest.webmanifest", http.StatusNotFound},
		{"/assets/app.js", http.StatusOK},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, requestWithSource(http.MethodGet, tc.path, "admin.example.com", "198.51.100.20:1234", "curl/8.0"))
		if w.Code != tc.status || strings.Contains(w.Body.String(), "management-spa-marker") {
			t.Errorf("asset exemption %s: status=%d want=%d body=%s", tc.path, w.Code, tc.status, w.Body.String())
		}
	}
}
