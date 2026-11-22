package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// firstGroupModelType 取 model_types 的第一个非空值，转小写；无值时返回空串。
func TestFirstGroupModelType(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{`["GPT","Claude"]`, "gpt"},
		{`["  Claude  ","GPT"]`, "claude"},
		{`["","GPT"]`, "gpt"},
		{`[]`, ""},
		{``, ""},
		{`not-json`, ""},
	}
	for _, item := range cases {
		if got := firstGroupModelType(item.raw); got != item.want {
			t.Fatalf("firstGroupModelType(%q) = %q，期望 %q", item.raw, got, item.want)
		}
	}
}

// 新账号继承所在分组的模型类型（取第一个值）。
func TestResolveNewAccountModelTypesUsesLinkedGroup(t *testing.T) {
	groups := []RelayGroup{
		{ExternalID: 1, Name: "A", RateMultiplier: 1, ModelTypesJSON: `["gpt"]`},
		{ExternalID: 2, Name: "B", RateMultiplier: 2, ModelTypesJSON: `["claude"]`},
	}
	links := []RelayAccountSnapshotLink{
		{AccountExternalID: 500, GroupExternalID: 1},
	}
	got := resolveNewAccountModelTypes(groups, links)
	if got[500] != "gpt" {
		t.Fatalf("账号 500 模型类型 = %q，期望 gpt：%+v", got[500], got)
	}
}

// 账号同属多个分组时取倍率最高的分组；倍率相同取名称靠前者。
func TestResolveNewAccountModelTypesPrefersHigherRate(t *testing.T) {
	groups := []RelayGroup{
		{ExternalID: 1, Name: "低倍率", RateMultiplier: 0.4, ModelTypesJSON: `["gpt"]`},
		{ExternalID: 2, Name: "高倍率", RateMultiplier: 1.2, ModelTypesJSON: `["claude"]`},
		{ExternalID: 3, Name: "同名A", RateMultiplier: 1.2, ModelTypesJSON: `["gemini"]`},
	}
	links := []RelayAccountSnapshotLink{
		{AccountExternalID: 500, GroupExternalID: 1},
		{AccountExternalID: 500, GroupExternalID: 2},
	}
	got := resolveNewAccountModelTypes(groups, links)
	if got[500] != "claude" {
		t.Fatalf("账号 500 模型类型 = %q，期望 claude（倍率更高的分组）：%+v", got[500], got)
	}
}

// 倍率相同取名称靠前的分组，结果稳定。
func TestResolveNewAccountModelTypesTieBreaksByName(t *testing.T) {
	groups := []RelayGroup{
		{ExternalID: 1, Name: "B组", RateMultiplier: 1, ModelTypesJSON: `["gpt"]`},
		{ExternalID: 2, Name: "A组", RateMultiplier: 1, ModelTypesJSON: `["claude"]`},
	}
	links := []RelayAccountSnapshotLink{
		{AccountExternalID: 500, GroupExternalID: 1},
		{AccountExternalID: 500, GroupExternalID: 2},
	}
	got := resolveNewAccountModelTypes(groups, links)
	if got[500] != "claude" {
		t.Fatalf("倍率相同应取名称靠前的 A组（claude），实际 %q：%+v", got[500], got)
	}
}

// 分组未配置模型类型时不设置。
func TestResolveNewAccountModelTypesSkipsGroupWithoutTypes(t *testing.T) {
	groups := []RelayGroup{
		{ExternalID: 1, Name: "空类型", RateMultiplier: 1, ModelTypesJSON: ``},
	}
	links := []RelayAccountSnapshotLink{
		{AccountExternalID: 500, GroupExternalID: 1},
	}
	if got := resolveNewAccountModelTypes(groups, links); len(got) != 0 {
		t.Fatalf("分组无模型类型时不应设置，实际 %+v", got)
	}
}

// 账号关联到未知分组时忽略。
func TestResolveNewAccountModelTypesIgnoresUnknownGroup(t *testing.T) {
	groups := []RelayGroup{
		{ExternalID: 1, Name: "A", RateMultiplier: 1, ModelTypesJSON: `["gpt"]`},
	}
	links := []RelayAccountSnapshotLink{
		{AccountExternalID: 500, GroupExternalID: 999},
	}
	if got := resolveNewAccountModelTypes(groups, links); len(got) != 0 {
		t.Fatalf("未知分组关联应被忽略，实际 %+v", got)
	}

}
func TestNewAccountNameMatcher(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		pattern string
		account string
		want    bool
	}{
		{name: "empty keeps old inheritance behavior", mode: "keyword", account: "https://example.com", want: false},
		{name: "keyword case insensitive", mode: "keyword", pattern: "HTTPS://", account: "https://example.com", want: true},
		{name: "keyword no match", mode: "keyword", pattern: "https://", account: "provider-a", want: false},
		{name: "regex match", mode: "regex", pattern: `^https?://`, account: "https://example.com", want: true},
		{name: "regex no match", mode: "regex", pattern: `^https?://`, account: "provider-a", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			matcher, err := newAccountNameMatcher(test.mode, test.pattern)
			if err != nil {
				t.Fatal(err)
			}
			if got := matcher(test.account); got != test.want {
				t.Fatalf("matcher(%q) = %v, want %v", test.account, got, test.want)
			}
		})
	}
}

func TestValidateNewAccountModelTypeMatchRejectsInvalidRegex(t *testing.T) {
	if err := ValidateNewAccountModelTypeMatch("regex", "["); err == nil {
		t.Fatal("invalid regex must be rejected")
	}
	if err := ValidateNewAccountModelTypeMatch("unknown", "foo"); err == nil {
		t.Fatal("unknown match mode must be rejected")
	}
}

func TestListUserAutoDisableLogsPageLimitsAndStableCursor(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	columns := []string{"id", "relay_station_id", "user_id", "email", "username", "risk_score", "threshold", "reasons_json", "association_evidence_json", "triggered_at", "created_at"}
	for _, limit := range []int{100, 200} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			stationID := uint(42)
			rows := make([][]driver.Value, limit+1)
			for index := range rows {
				rows[index] = []driver.Value{int64(1000 - index), int64(stationID), int64(7), "user@example.invalid", "user", int64(60), int64(50), `[]`, `{}`, at, at}
			}
			repo, _ := newDegradationSQL(t,
				degradationSQLStep{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(limit + 25)}}, check: func(_ string, args []driver.NamedValue) {
					if len(args) != 1 || args[0].Value != int64(stationID) {
						t.Fatalf("count query escaped station scope: %+v", args)
					}
				}},
				degradationSQLStep{contains: `FROM "relay_user_auto_disable_logs"`, columns: columns, rows: rows, check: func(query string, args []driver.NamedValue) {
					if !strings.Contains(query, `ORDER BY triggered_at DESC, id DESC`) || len(args) != 2 || args[0].Value != int64(stationID) || args[1].Value != int64(limit+1) {
						t.Fatalf("unstable or unscoped page query: SQL=%s args=%+v", query, args)
					}
				}},
			)
			page, err := repo.ListUserAutoDisableLogsPage(stationID, limit, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Items) != limit || !page.HasMore || page.Total != int64(limit+25) || page.NextCursor == "" {
				t.Fatalf("unexpected page boundary: len=%d more=%v total=%d cursor=%q", len(page.Items), page.HasMore, page.Total, page.NextCursor)
			}
			cursorTime, cursorID, err := decodeUserAutoDisableCursor(page.NextCursor)
			if err != nil || !cursorTime.Equal(at) || cursorID != uint(page.Items[limit-1].ID) {
				t.Fatalf("cursor does not identify the final returned row: time=%v id=%d err=%v", cursorTime, cursorID, err)
			}
		})
	}
}

func TestListUserAutoDisableLogsPageRejectsInvalidCursorBeforeQuery(t *testing.T) {
	repo, _ := newDegradationSQL(t)
	if _, err := repo.ListUserAutoDisableLogsPage(1, 100, "not-a-cursor"); err == nil {
		t.Fatal("invalid cursor was accepted")
	}
}

func TestListUserAutoDisableLogsPagePropagatesQueryFailures(t *testing.T) {
	queryErr := errors.New("local history query failed")
	columns := []string{"id", "relay_station_id", "user_id", "email", "username", "risk_score", "threshold", "reasons_json", "association_evidence_json", "triggered_at", "created_at"}
	for _, failOnList := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail_on_list_%v", failOnList), func(t *testing.T) {
			steps := []degradationSQLStep{}
			if failOnList {
				steps = append(steps, degradationSQLStep{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}})
				steps = append(steps, degradationSQLStep{contains: `FROM "relay_user_auto_disable_logs"`, columns: columns, err: queryErr})
			} else {
				steps = append(steps, degradationSQLStep{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, err: queryErr})
			}
			repo, _ := newDegradationSQL(t, steps...)
			if _, err := repo.ListUserAutoDisableLogsPage(9, 100, ""); !errors.Is(err, queryErr) {
				t.Fatalf("query failure not propagated: %v", err)
			}
		})
	}
}

func TestListUserAutoDisableLogsPageCursorIsStationScoped(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	cursor := encodeUserAutoDisableCursor(RelayUserAutoDisableLog{TriggeredAt: at, ID: 50})
	columns := []string{"id", "relay_station_id", "user_id", "email", "username", "risk_score", "threshold", "reasons_json", "association_evidence_json", "triggered_at", "created_at"}
	rows := [][]driver.Value{{int64(49), int64(9), int64(7), "user@example.invalid", "user", int64(60), int64(50), `[]`, `{}`, at.Add(-time.Second), at}}
	repo, _ := newDegradationSQL(t,
		degradationSQLStep{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}, check: func(_ string, args []driver.NamedValue) {
			if len(args) != 1 || args[0].Value != int64(9) {
				t.Fatalf("count escaped requested station: %+v", args)
			}
		}},
		degradationSQLStep{contains: `triggered_at <`, columns: columns, rows: rows, check: func(query string, args []driver.NamedValue) {
			if !strings.Contains(query, `triggered_at =`) || !strings.Contains(query, `id <`) || len(args) != 5 || args[0].Value != int64(9) || args[3].Value != int64(50) || args[4].Value != int64(101) {
				t.Fatalf("cursor query is not stable or station-scoped: SQL=%s args=%+v", query, args)
			}
		}},
	)
	page, err := repo.ListUserAutoDisableLogsPage(9, 100, cursor)
	if err != nil || len(page.Items) != 1 || page.HasMore || page.Total != 1 {
		t.Fatalf("cursor page result=%+v err=%v", page, err)
	}
}

func TestConfirmedRegistrationAuditEvidenceIsStationScoped(t *testing.T) {
	columns := []string{"id", "relay_station_id", "audit_log_id", "action", "audit_created_at", "status_code", "client_ip", "matched_user_id", "match_status", "email_fingerprint", "scan_complete", "detail_fetched_at", "last_seen_at", "retry_after", "last_error_code", "created_at", "updated_at"}
	repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `FROM "relay_registration_audit_evidence"`, columns: columns, rows: [][]driver.Value{{int64(1), int64(9), int64(77), "auth.register", time.Now(), int64(201), "203.0.113.10", int64(7), "confirmed", "fingerprint", true, nil, time.Now(), nil, "", time.Now(), time.Now()}}, check: func(query string, args []driver.NamedValue) {
		if !strings.Contains(query, `relay_station_id =`) || !strings.Contains(query, `match_status =`) || !strings.Contains(query, `scan_complete =`) || len(args) != 5 || args[0].Value != int64(9) || args[1].Value != int64(7) || args[2].Value != int64(8) || args[3].Value != "confirmed" || args[4].Value != true {
			t.Fatalf("cache query escaped its station/completeness scope: SQL=%s args=%+v", query, args)
		}
	}})
	rows, err := repo.ConfirmedRegistrationAuditEvidence(context.Background(), 9, []int64{7, 8})
	if err != nil || len(rows) != 1 || rows[0].RelayStationID != 9 || rows[0].MatchedUserID != 7 || !rows[0].ScanComplete {
		t.Fatalf("confirmed cached evidence=%+v err=%v", rows, err)
	}
}

func TestReplaceRegistrationAuditEvidenceWritesOnlyMinimalProjection(t *testing.T) {
	stationID := uint(9)
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	cacheColumns := []string{"id", "relay_station_id", "audit_log_id", "action", "audit_created_at", "status_code", "client_ip", "matched_user_id", "match_status", "email_fingerprint", "scan_complete", "detail_fetched_at", "last_seen_at", "retry_after", "last_error_code", "created_at", "updated_at"}
	repo, state := newDegradationSQL(t,
		degradationSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(stationID)}}, check: func(_ string, args []driver.NamedValue) {
			if len(args) == 0 || args[0].Value != int64(stationID) {
				t.Fatalf("station lock was not scoped: %+v", args)
			}
		}},
		degradationSQLStep{contains: `FROM "relay_registration_audit_evidence"`, columns: cacheColumns},
		degradationSQLStep{contains: `INSERT INTO "relay_registration_audit_evidence"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}, check: func(query string, args []driver.NamedValue) {
			if !strings.Contains(query, `ON CONFLICT`) || !strings.Contains(query, `email_fingerprint`) || !strings.Contains(query, `scan_complete`) {
				t.Fatalf("cache upsert lacks keyed, completed evidence fields: %s", query)
			}
			fingerprintFound := false
			for _, arg := range args {
				if arg.Value == "keyed-digest" {
					fingerprintFound = true
				}
				if arg.Value == "person@example.com" || strings.Contains(fmt.Sprint(arg.Value), `request_body`) {
					t.Fatalf("raw email/request body reached the persistence layer: %+v", arg)
				}
			}
			if !fingerprintFound {
				t.Fatalf("email fingerprint missing from cache write args: %+v", args)
			}
		}},
	)
	fetchedAt := at.Add(time.Second)
	err := repo.ReplaceRegistrationAuditEvidence(context.Background(), stationID, at, true, []RelayRegistrationAuditEvidence{{
		AuditLogID: 77, Action: "auth.register", AuditCreatedAt: at, StatusCode: 201,
		ClientIP: "203.0.113.10", MatchedUserID: 7, MatchStatus: "confirmed",
		EmailFingerprint: "keyed-digest", DetailFetchedAt: &fetchedAt,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if state.commits != 1 || state.rollbacks != 0 {
		t.Fatalf("cache publish transaction state: commits=%d rollbacks=%d", state.commits, state.rollbacks)
	}
}

func TestReplaceRegistrationAuditEvidenceRejectsInvalidRowsWithoutSQL(t *testing.T) {
	repo, _ := newDegradationSQL(t)
	if err := repo.ReplaceRegistrationAuditEvidence(context.Background(), 0, time.Now(), true, nil); err == nil {
		t.Fatal("zero station id was accepted")
	}
	if err := repo.ReplaceRegistrationAuditEvidence(context.Background(), 1, time.Now(), true, []RelayRegistrationAuditEvidence{{AuditLogID: 0}}); err == nil {
		t.Fatal("reserved watermark id was accepted as evidence")
	}
	if err := repo.ReplaceRegistrationAuditEvidence(context.Background(), 1, time.Now(), true, []RelayRegistrationAuditEvidence{{AuditLogID: 7}, {AuditLogID: 7}}); err == nil {
		t.Fatal("duplicate audit IDs were accepted")
	}
}

func TestFilterNewAccountModelTypeLinksOnlyExcludesMatchingNewNames(t *testing.T) {
	accounts := []RelayAccount{
		{ExternalID: 1, Name: "https://vendor.example"},
		{ExternalID: 2, Name: "regular-account"},
	}
	links := []RelayAccountSnapshotLink{
		{AccountExternalID: 1, GroupExternalID: 10},
		{AccountExternalID: 2, GroupExternalID: 10},
	}
	eligible, err := filterNewAccountModelTypeLinks(accounts, links, "keyword", "https://")
	if err != nil {
		t.Fatal(err)
	}
	modelTypes := resolveNewAccountModelTypes([]RelayGroup{{ExternalID: 10, Name: "gpt", RateMultiplier: 1, ModelTypesJSON: `["gpt"]`}}, eligible)
	if _, ok := modelTypes[1]; ok {
		t.Fatal("matching account must not inherit a model type")
	}
	if modelTypes[2] != "gpt" {
		t.Fatalf("non-matching account model type = %q, want gpt", modelTypes[2])
	}
}
