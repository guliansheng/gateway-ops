package storage

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func dryRunAccessLogsDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: &sql.DB{}}), &gorm.Config{DryRun: true, DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestAccessLogQueryDefaultsToAdminAndEscapesSearch(t *testing.T) {
	db := dryRunAccessLogsDB(t)
	filter := AccessLogFilter{Search: `%_\\secret`, Kind: "api", Outcome: "error", Source: "http", Page: 2, PageSize: 25}
	var rows []AccessLog
	result := accessLogQuery(db, filter).Order("occurred_at DESC, id DESC").Offset(25).Limit(25).Find(&rows)
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	sql := result.Statement.SQL.String()
	if !strings.Contains(sql, "scope") || !strings.Contains(sql, "ILIKE") {
		t.Fatalf("query omitted expected filters: %s", sql)
	}
	if strings.Contains(sql, `%_\\secret`) {
		t.Fatalf("search term was interpolated into SQL: %s", sql)
	}
	if len(result.Statement.Vars) == 0 || result.Statement.Vars[0] != "admin" {
		t.Fatalf("default scope var = %#v", result.Statement.Vars)
	}
	foundEscapedSearch := false
	for _, value := range result.Statement.Vars {
		if text, ok := value.(string); ok && strings.Contains(text, `\%`) && strings.Contains(text, `\_`) {
			foundEscapedSearch = true
		}
	}
	if !foundEscapedSearch {
		t.Fatalf("escaped search parameter not found in vars: %#v", result.Statement.Vars)
	}
}

func TestAccessLogsInsertEmptyIsSafeWithoutDatabase(t *testing.T) {
	store := &AccessLogs{}
	if err := store.Insert(context.Background(), nil); err != nil {
		t.Fatalf("empty insert returned error: %v", err)
	}
}
