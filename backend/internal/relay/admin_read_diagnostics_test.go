package relay

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func adminReadDiagnosticRecords(t *testing.T, buffer *bytes.Buffer, forbidden ...string) []map[string]any {
	t.Helper()
	for _, secret := range forbidden {
		if strings.Contains(buffer.String(), secret) {
			t.Fatalf("admin-read log includes forbidden fixture text %q", secret)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(buffer.Bytes()))
	var records []map[string]any
	for {
		var record map[string]any
		if err := decoder.Decode(&record); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("invalid structured slog record: %v", err)
		}
		allowed := map[string]bool{"time": true, "level": true, "msg": true, "source_ref": true,
			"reader": true, "route": true, "http_status": true, "retry_after_ms": true}
		if len(record) != len(allowed) {
			t.Fatalf("unexpected diagnostic field count: %d", len(record))
		}
		for key := range record {
			if !allowed[key] {
				t.Fatalf("unbounded or raw diagnostic field %q", key)
			}
		}
		if record["msg"] != "relay admin read rate limited" || record["level"] != "WARN" || record["http_status"] != float64(429) {
			t.Fatalf("incorrect rate-limit log identity: %+v", record)
		}
		source, ok := record["source_ref"].(string)
		if !ok || len(source) != 12 {
			t.Fatal("source_ref is not a bounded 12-character reference")
		}
		if _, err := hex.DecodeString(source); err != nil {
			t.Fatal("source_ref is not an opaque hex digest")
		}
		reader, _ := record["reader"].(string)
		if !map[string]bool{"financial": true, "monitor": true, "metadata": true, "pricing": true, "other": true}[reader] {
			t.Fatalf("unbounded reader label: %q", reader)
		}
		route, _ := record["route"].(string)
		if !map[string]bool{"usage_stats": true, "usage_logs": true, "request_errors": true, "accounts": true, "groups": true, "models": true, "other": true}[route] {
			t.Fatalf("unbounded route label: %q", route)
		}
		retryAfter, ok := record["retry_after_ms"].(float64)
		if !ok || retryAfter <= 0 || retryAfter > float64((5*time.Minute).Milliseconds()) {
			t.Fatalf("RetryAfter is not a positive bounded duration: %v", record["retry_after_ms"])
		}
		records = append(records, record)
	}
	return records
}

func TestAdminReadDiagnosticsRouteWhitelistIgnoresPrivateValues(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/api/v1/admin/usage/stats", "usage_stats"},
		{"/api/v1/admin/usage", "usage_logs"},
		{"/api/v1/admin/ops/request-errors", "request_errors"},
		{"/api/v1/admin/accounts", "accounts"},
		{"/api/v1/admin/groups", "groups"},
		{"/api/v1/admin/groups/all", "groups"},
		{"/v1/models", "models"},
		{"/api/v1/admin/accounts/fixture-path-secret", "other"},
		{"/api/v1/admin/usage/stats/fixture-path-secret", "other"},
		{"/fixture-path-secret", "other"},
	} {
		endpoint := "https://fixture-user-secret:fixture-password-secret@fixture-host-secret.test" + tc.path + "?key=fixture-query-secret&email=fixture-email-secret#fixture-fragment-secret"
		if got := adminReadRoute(endpoint); got != tc.want {
			t.Fatalf("route classification=%q, want=%q", got, tc.want)
		}
	}
	for _, endpoint := range []string{"https://fixture-host-secret.test/%zz?fixture-query-secret", "://fixture-path-secret", "https://fixture-host-secret.test/"} {
		if got := adminReadRoute(endpoint); got != "other" {
			t.Fatalf("invalid/private route escaped fallback: %q", got)
		}
	}
}

func TestAdminReadDiagnosticsRecordUsesOnlyFiniteSafeFields(t *testing.T) {
	for _, reader := range []string{"financial", "monitor", "metadata", "pricing", "fixture-reader-secret\nraw error"} {
		t.Run(reader, func(t *testing.T) {
			var buffer bytes.Buffer
			svc := NewService(nil, nil)
			svc.SetAdminReadLogger(slog.New(slog.NewJSONHandler(&buffer, nil)))
			endpoint := "https://fixture-user-secret:fixture-password-secret@fixture-host-secret.test/fixture-path-secret?api_key=fixture-query-secret#fixture-fragment-secret"
			key := "fixture-credential-secret"
			svc.recordAdminReadRateLimit(endpoint, key, "fixture-retry-header-secret raw upstream error", reader)
			records := adminReadDiagnosticRecords(t, &buffer, "fixture-", "raw upstream error", "raw error", "https://", "api_key", "Authorization", "x-api-key")
			if len(records) != 1 {
				t.Fatalf("record count=%d, want=1", len(records))
			}
			wantReader := reader
			if strings.Contains(reader, "fixture-") {
				wantReader = "other"
			}
			if records[0]["reader"] != wantReader || records[0]["route"] != "other" || records[0]["source_ref"] != monitorSourceKey(endpoint, key)[:12] {
				t.Fatalf("incorrect sanitized diagnostic labels: %+v", records[0])
			}
			if records[0]["retry_after_ms"].(float64) < 59000 {
				t.Fatal("invalid Retry-After header did not use safe default cooldown")
			}
		})
	}
}

func TestAdminReadDiagnosticsCooldownLogsOnceAndIsolatesSources(t *testing.T) {
	var buffer bytes.Buffer
	svc := NewService(nil, nil)
	svc.SetAdminReadLogger(slog.New(slog.NewJSONHandler(&buffer, nil)))
	first := "https://fixture-source-one.test/api/v1/admin/usage/stats?key=fixture-query-secret"
	key := "fixture-credential-secret"
	svc.recordAdminReadRateLimit(first, key, "17", "financial")
	svc.recordAdminReadRateLimit("https://fixture-source-one.test/api/v1/admin/usage?private=fixture-query-secret", key, "40", "monitor")
	svc.recordAdminReadRateLimit("https://fixture-source-one.test/api/v1/admin/accounts/fixture-path-secret", key, "40", "metadata")
	records := adminReadDiagnosticRecords(t, &buffer, "fixture-", "https://", "api_key", "private")
	if len(records) != 1 || records[0]["reader"] != "financial" || records[0]["route"] != "usage_stats" {
		t.Fatal("continuous shared-source cooldown emitted duplicate logs or changed initial attribution")
	}
	if records[0]["retry_after_ms"].(float64) < 16000 || records[0]["retry_after_ms"].(float64) > 17000 {
		t.Fatal("initial rate-limit log did not report bounded RetryAfter")
	}
	if remaining := svc.monitorSourceCooldownRemaining(first, key); remaining < 39*time.Second || remaining > 40*time.Second {
		t.Fatal("suppressed duplicate log prevented extending the shared cooldown")
	}
	svc.recordAdminReadRateLimit("https://fixture-source-two.test/v1/models?token=fixture-query-secret", key, "7", "pricing")
	svc.recordAdminReadRateLimit(first, "fixture-other-credential-secret", "7", "metadata")
	records = adminReadDiagnosticRecords(t, &buffer, "fixture-", "https://", "token", "Authorization")
	if len(records) != 3 || records[1]["reader"] != "pricing" || records[1]["route"] != "models" {
		t.Fatal("another source or credential did not emit its independent diagnostic")
	}
	if records[0]["source_ref"] == records[1]["source_ref"] || records[0]["source_ref"] == records[2]["source_ref"] || records[1]["source_ref"] == records[2]["source_ref"] {
		t.Fatal("different fixture sources/credentials were not isolated")
	}
	// Start a new cold period without waiting on wall time or making requests.
	svc.monitorSourceMu.Lock()
	svc.monitorSourceCooldowns[monitorSourceKey(first, key)] = time.Now().Add(-time.Second)
	svc.monitorSourceMu.Unlock()
	svc.recordAdminReadRateLimit(first, key, "7", "monitor")
	records = adminReadDiagnosticRecords(t, &buffer, "fixture-", "https://", "key=")
	if len(records) != 4 || records[3]["source_ref"] != records[0]["source_ref"] || records[3]["reader"] != "monitor" {
		t.Fatal("new cooldown period did not emit exactly one safe diagnostic")
	}
}

func TestAdminReadDiagnosticsHTTP429HooksDoNotLogSecrets(t *testing.T) {
	for _, tc := range []struct {
		reader string
		path   string
	}{
		{"monitor", "/api/v1/admin/usage"},
		{"metadata", "/api/v1/admin/accounts/fixture-path-secret"},
		{"financial", "/api/v1/admin/usage/stats"},
	} {
		t.Run(tc.reader, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("x-api-key") != "fixture-credential-secret" || r.URL.Query().Get("token") != "fixture-query-secret" {
					t.Error("HTTP fixture did not receive private header/query sentinels")
				}
				w.Header().Set("Retry-After", "7")
				w.Header().Set("X-Private", "fixture-response-header-secret")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"message":"fixture-raw-error-secret","body":"fixture-body-secret","key":"fixture-upstream-credential-secret"}`)
			}))
			defer server.Close()
			var buffer bytes.Buffer
			svc := NewService(nil, nil)
			svc.SetAdminReadLogger(slog.New(slog.NewJSONHandler(&buffer, nil)))
			endpoint := server.URL + tc.path + "?token=fixture-query-secret"
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var err error
			switch tc.reader {
			case "monitor":
				var page monitorRemotePage[monitorRemoteUsage]
				err = svc.getMonitorPageData(ctx, endpoint, "fixture-credential-secret", &page)
			case "financial":
				page := channelStatisticsRemote{requireCosts: true}
				err = svc.getChannelStatisticsPageDataOnce(ctx, endpoint, "fixture-credential-secret", &page)
			default:
				var value map[string]any
				err = svc.get(ctx, endpoint, "fixture-credential-secret", &value)
			}
			var limited *UpstreamRateLimitError
			if !errors.As(err, &limited) || !errors.Is(err, remoteHTTPStatusError(http.StatusTooManyRequests)) {
				t.Fatal("HTTP fixture did not preserve typed HTTP 429 behavior")
			}
			for _, secret := range []string{"fixture-", server.URL, "x-api-key", "token="} {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("HTTP 429 error string exposed raw request/response data")
				}
			}
			records := adminReadDiagnosticRecords(t, &buffer, "fixture-", server.URL, "http://", "x-api-key", "X-Private", "token=", "body", "error")
			if len(records) != 1 || records[0]["reader"] != tc.reader || records[0]["source_ref"] != monitorSourceKey(endpoint, "fixture-credential-secret")[:12] {
				t.Fatal("real HTTP 429 hook did not emit one safe reader diagnostic")
			}
			if len(svc.monitorPageSlots) != 0 {
				t.Fatal("HTTP 429 hook leaked a shared read slot")
			}
		})
	}
}
