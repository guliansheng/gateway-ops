package storage

import (
	"context"
	"os"
	"testing"
	"time"
)

// This opt-in test uses only a fresh schema in an explicitly disposable database.
// It never runs the application's full migration or uses application credentials.
func TestAccessLogsPostgresAcceptance(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	migration, err := os.ReadFile("../../migrations/0016_access_logs.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(string(migration)).Error; err != nil {
		t.Fatal(err)
	}
	// The SQL migration and the startup GORM migration must be compatible.
	if err := db.AutoMigrate(&AccessLog{}); err != nil {
		t.Fatal(err)
	}
	store := NewAccessLogs(db)
	now := time.Now().UTC()
	fingerprint := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	records := []AccessLog{
		{OccurredAt: now.Add(-48 * time.Hour), Scope: "admin", Kind: "page", Source: "http", ClientIP: "192.0.2.1", Path: "/old", Outcome: "allowed", StatusCode: 200},
		{OccurredAt: now.Add(-time.Second), Scope: "admin", Kind: "login_attempt", Source: "http", ClientIP: "192.0.2.2", Path: "/api/auth/login", Outcome: "login_failed", StatusCode: 401, Fingerprint: fingerprint},
		{OccurredAt: now, Scope: "admin", Kind: "api", Source: "http", ClientIP: "192.0.2.3", Path: "/api/private%_literal", Outcome: "blocked", StatusCode: 403, Fingerprint: fingerprint},
		{OccurredAt: now, Scope: "public", Kind: "page", Source: "browser", ClientIP: "192.0.2.4", Path: "/public/help/1", Outcome: "allowed", StatusCode: 204},
	}
	ctx := context.Background()
	if err := store.Insert(ctx, records); err != nil {
		t.Fatal(err)
	}
	page, err := store.List(ctx, AccessLogFilter{Page: 1, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 || len(page.Items) != 2 || page.Items[0].Path != "/api/private%_literal" || page.Stats.Blocked != 1 || page.Stats.Unauthorized != 1 || page.Stats.UniqueIPs != 3 || page.Stats.UniqueFingerprints != 1 {
		t.Fatalf("default admin filter, ordering, pagination or aggregates incorrect: %+v", page)
	}
	page, err = store.List(ctx, AccessLogFilter{Scope: "all", Search: "%_"})
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Path != "/api/private%_literal" {
		t.Fatalf("literal wildcard search: page=%+v error=%v", page, err)
	}
	from := now.Add(-time.Minute)
	page, err = store.List(ctx, AccessLogFilter{Scope: "all", IP: "192.0.2.2", Fingerprint: fingerprint, From: &from, Outcome: "login_failed"})
	if err != nil || page.Total != 1 || page.Items[0].StatusCode != 401 {
		t.Fatalf("combined filters: page=%+v error=%v", page, err)
	}
	if err := store.Prune(ctx, 1, 1000); err != nil {
		t.Fatal(err)
	}
	page, err = store.List(ctx, AccessLogFilter{Scope: "all"})
	if err != nil || page.Total != 3 {
		t.Fatalf("retention pruning: total=%d error=%v", page.Total, err)
	}
	if err := store.Prune(ctx, 365, 2); err != nil {
		t.Fatal(err)
	}
	page, err = store.List(ctx, AccessLogFilter{Scope: "all"})
	if err != nil || page.Total != 2 || page.Stats.Blocked != 1 {
		t.Fatalf("count pruning: page=%+v error=%v", page, err)
	}

	noisyIP := "198.51.100.99"
	warningRecords := []AccessLog{
		{OccurredAt: now.Add(-4 * time.Minute), Scope: "admin", Kind: "page", Source: "browser", ClientIP: noisyIP, Path: "/settings", Outcome: "allowed", StatusCode: 204},
		{OccurredAt: now.Add(-3 * time.Minute), Scope: "admin", Kind: "api", Source: "http", ClientIP: noisyIP, Path: "/api/channels", Outcome: "allowed", StatusCode: 200},
		{OccurredAt: now.Add(-2 * time.Minute), Scope: "admin", Kind: "api", Source: "http", ClientIP: noisyIP, Path: "/api/channels", Outcome: "allowed", StatusCode: 200},
		{OccurredAt: now.Add(-time.Minute), Scope: "admin", Kind: "login_attempt", Source: "http", ClientIP: noisyIP, Path: "/api/auth/login", Outcome: "login_failed", StatusCode: 401},
		{OccurredAt: now.Add(-time.Second), Scope: "admin", Kind: "page", Source: "http", ClientIP: noisyIP, Path: "/settings/access", Outcome: "allowed", StatusCode: 200},
		{OccurredAt: now.Add(-time.Minute), Scope: "admin", Kind: "asset", Source: "http", ClientIP: noisyIP, Path: "/assets/app.js", Outcome: "allowed", StatusCode: 200},
		{OccurredAt: now.Add(-time.Minute), Scope: "public", Kind: "api", Source: "http", ClientIP: noisyIP, Path: "/api/public/status", Outcome: "allowed", StatusCode: 200},
		{OccurredAt: now.Add(-6 * time.Minute), Scope: "admin", Kind: "api", Source: "http", ClientIP: "198.51.100.98", Path: "/api/old", Outcome: "allowed", StatusCode: 200},
		{OccurredAt: now.Add(-time.Minute), Scope: "admin", Kind: "api", Source: "http", ClientIP: "unknown", Path: "/api/unknown", Outcome: "allowed", StatusCode: 200},
	}
	for range 4 {
		warningRecords = append(warningRecords, AccessLog{OccurredAt: now, Scope: "admin", Kind: "api", Source: "http", ClientIP: "198.51.100.97", Path: "/api/normal", Outcome: "allowed", StatusCode: 200})
	}
	if err := store.Insert(ctx, warningRecords); err != nil {
		t.Fatal(err)
	}
	warnings, err := store.RecentWarnings(ctx, now.Add(-5*time.Minute), 5, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 {
		t.Fatalf("warning list = %+v; want only over-threshold admin IP", warnings)
	}
	warning := warnings[0]
	if warning.ClientIP != noisyIP || warning.TotalRequests != 5 || warning.PageRequests != 2 || warning.APIRequests != 3 || warning.UniquePaths != 4 || len(warning.TopPaths) != 3 {
		t.Fatalf("warning summary = %+v", warning)
	}
	if warning.TopPaths[0].Path != "/api/channels" || warning.TopPaths[0].Requests != 2 {
		t.Fatalf("top repeated path = %+v", warning.TopPaths)
	}
}
