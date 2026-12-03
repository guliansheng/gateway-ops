package storage

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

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

func TestAccessLogQueryYesterdayUsesExclusiveEndAndCustomToRemainsInclusive(t *testing.T) {
	since := time.Date(2026, time.March, 8, 0, 0, 0, 0, time.FixedZone("fixture", -5*60*60))
	until := since.AddDate(0, 0, 1)
	for _, test := range []struct {
		name        string
		toExclusive bool
		operator    string
	}{
		{name: "yesterday calendar range", toExclusive: true, operator: "occurred_at <"},
		{name: "explicit custom endpoint", toExclusive: false, operator: "occurred_at <="},
	} {
		t.Run(test.name, func(t *testing.T) {
			filter := AccessLogFilter{Scope: "all", From: &since, To: &until, ToExclusive: test.toExclusive}
			var rows []AccessLog
			result := accessLogQuery(dryRunAccessLogsDB(t), filter).Find(&rows)
			if result.Error != nil {
				t.Fatal(result.Error)
			}
			sql := strings.ToLower(result.Statement.SQL.String())
			if !strings.Contains(sql, test.operator) || !strings.Contains(sql, "occurred_at >=") {
				t.Fatalf("range SQL = %s, want inclusive start and %s", sql, test.operator)
			}
			if len(result.Statement.Vars) != 2 || result.Statement.Vars[0] != since || result.Statement.Vars[1] != until {
				t.Fatalf("range SQL args = %#v, want bounds %s..%s", result.Statement.Vars, since, until)
			}
		})
	}
}

func TestAccessLogsInsertEmptyIsSafeWithoutDatabase(t *testing.T) {
	store := &AccessLogs{}
	if err := store.Insert(context.Background(), nil); err != nil {
		t.Fatalf("empty insert returned error: %v", err)
	}
}
