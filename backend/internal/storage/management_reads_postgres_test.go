package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Original queries are the independent semantic oracle for the bounded lookup.
// Only an explicitly supplied disposable PostgreSQL database is used.
const managementRateBaselineSQL = `
	SELECT channels.*, rate_changes.latest_ratio_changed_at
	FROM channels
	LEFT JOIN (
		SELECT changes.channel_id, MAX(changes.changed_at) AS latest_ratio_changed_at
		FROM rate_change_logs AS changes
		JOIN rate_snapshots AS snapshots
			ON snapshots.channel_id = changes.channel_id AND snapshots.model_name = changes.model_name
		WHERE changes.old_ratio IS NOT NULL AND changes.old_ratio <> changes.new_ratio
			AND ABS(changes.new_ratio - snapshots.ratio) <= 0.000000001
		GROUP BY changes.channel_id
	) AS rate_changes ON rate_changes.channel_id = channels.id
	WHERE channels.deleted_at IS NULL
	ORDER BY rate_changes.latest_ratio_changed_at DESC NULLS LAST, channels.id ASC`

const managementLatestRatesBaselineSQL = `
	SELECT DISTINCT ON (snapshots.channel_id, snapshots.model_name) changes.*
	FROM rate_snapshots AS snapshots
	JOIN rate_change_logs AS changes
		ON changes.channel_id = snapshots.channel_id AND changes.model_name = snapshots.model_name
	WHERE changes.old_ratio IS NOT NULL AND changes.old_ratio <> changes.new_ratio
		AND ABS(changes.new_ratio - snapshots.ratio) <= 0.000000001
	%s
	ORDER BY snapshots.channel_id ASC, snapshots.model_name ASC, changes.changed_at DESC, changes.id DESC`

func TestManagementReadsPostgresEquivalentHistorySemantics(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	if err := db.AutoMigrate(&Channel{}, &RateSnapshot{}, &RateChangeLog{}); err != nil {
		t.Fatal(err)
	}
	for id := uint(1); id <= 9; id++ {
		item := Channel{ID: id, Name: fmt.Sprintf("fixture-%d", id), Type: ChannelTypeNewAPI, SiteURL: "https://fixture.invalid"}
		if err := db.Create(&item).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Delete(&Channel{}, 9).Error; err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	snapshots := []RateSnapshot{
		{ChannelID: 1, ModelName: "a", Ratio: 2}, {ChannelID: 1, ModelName: "b", Ratio: 3},
		{ChannelID: 2, ModelName: "a", Ratio: 1.0000000005}, {ChannelID: 3, ModelName: "completion-only", Ratio: 2},
		{ChannelID: 4, ModelName: "no-log", Ratio: 1}, {ChannelID: 6, ModelName: "recreated", Ratio: 4},
		{ChannelID: 7, ModelName: "mismatch", Ratio: 2}, {ChannelID: 8, ModelName: "tie", Ratio: 2},
		{ChannelID: 9, ModelName: "deleted-channel", Ratio: 2},
	}
	if err := db.Create(&snapshots).Error; err != nil {
		t.Fatal(err)
	}
	one, two := 1.0, 2.0
	logs := []RateChangeLog{
		{ChannelID: 1, ModelName: "a", OldRatio: &one, NewRatio: 2, ChangedAt: at},
		{ChannelID: 1, ModelName: "a", OldRatio: &two, NewRatio: 1, ChangedAt: at.Add(time.Hour)},
		{ChannelID: 1, ModelName: "b", OldRatio: &one, NewRatio: 3, ChangedAt: at.Add(20 * time.Minute)},
		{ChannelID: 2, ModelName: "a", OldRatio: &two, NewRatio: 1, ChangedAt: at.Add(30 * time.Minute)},
		{ChannelID: 3, ModelName: "completion-only", OldRatio: &two, NewRatio: 2, NewCompletionRatio: 9, ChangedAt: at.Add(2 * time.Hour)},
		{ChannelID: 4, ModelName: "no-log", NewRatio: 1, ChangedAt: at.Add(2 * time.Hour)},
		{ChannelID: 5, ModelName: "removed", OldRatio: &one, NewRatio: 2, ChangedAt: at.Add(3 * time.Hour)},
		{ChannelID: 6, ModelName: "recreated", OldRatio: &one, NewRatio: 4, ChangedAt: at.Add(10 * time.Minute)},
		{ChannelID: 7, ModelName: "mismatch", OldRatio: &one, NewRatio: 5, ChangedAt: at.Add(2 * time.Hour)},
		{ChannelID: 8, ModelName: "tie", OldRatio: &one, NewRatio: 2, ChangedAt: at.Add(40 * time.Minute)},
		{ChannelID: 8, ModelName: "tie", OldRatio: &one, NewRatio: 2, ChangedAt: at.Add(40 * time.Minute)},
		{ChannelID: 9, ModelName: "deleted-channel", OldRatio: &one, NewRatio: 2, ChangedAt: at.Add(4 * time.Hour)},
	}
	if err := db.Create(&logs).Error; err != nil {
		t.Fatal(err)
	}
	var baseline []Channel
	if err := db.Raw(managementRateBaselineSQL).Scan(&baseline).Error; err != nil {
		t.Fatal(err)
	}
	actual, err := NewChannels(db).ListForManagement()
	if err != nil || !reflect.DeepEqual(actual, baseline) {
		t.Fatalf("management history/order differs from baseline: %v", err)
	}
	var ids []uint
	for _, item := range actual {
		ids = append(ids, item.ID)
	}
	if !reflect.DeepEqual(ids, []uint{8, 2, 1, 6, 3, 4, 5, 7}) || actual[4].LatestRatioChangedAt != nil {
		t.Fatalf("current/deleted/completion-only semantics: %v", ids)
	}
	for _, id := range []uint{0, 1, 2, 3, 5, 7, 8, 9} {
		scope := ""
		if id != 0 {
			scope = fmt.Sprintf("AND snapshots.channel_id = %d", id)
		}
		var baseline []RateChangeLog
		if err := db.Raw(fmt.Sprintf(managementLatestRatesBaselineSQL, scope)).Scan(&baseline).Error; err != nil {
			t.Fatal(err)
		}
		actual, err := NewRates(db).ListLatestRatioChanges(id)
		if err != nil || !reflect.DeepEqual(actual, baseline) {
			t.Fatalf("latest ratio transitions differ for channel %d: %v", id, err)
		}
		if id == 8 && (len(actual) != 1 || actual[0].ID != logs[10].ID) {
			t.Fatal("equal-timestamp tie did not retain greatest ID")
		}
	}
}

type managementQueryRecorder struct {
	logger.Interface
	sql string
}

func (r *managementQueryRecorder) Trace(_ context.Context, _ time.Time, query func() (string, int64), _ error) {
	r.sql, _ = query()
}

type managementExplainPlan struct {
	NodeType         string                  `json:"Node Type"`
	IndexName        string                  `json:"Index Name"`
	ActualRows       float64                 `json:"Actual Rows"`
	ActualLoops      float64                 `json:"Actual Loops"`
	SharedHitBlocks  float64                 `json:"Shared Hit Blocks"`
	SharedReadBlocks float64                 `json:"Shared Read Blocks"`
	Plans            []managementExplainPlan `json:"Plans"`
}

type managementExplain struct {
	Plan          managementExplainPlan `json:"Plan"`
	ExecutionTime float64               `json:"Execution Time"`
}

func managementExplainQuery(t *testing.T, db *gorm.DB, query string) managementExplain {
	t.Helper()
	var raw string
	if err := db.Raw("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) " + query).Scan(&raw).Error; err != nil {
		t.Fatal(err)
	}
	var plans []managementExplain
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("invalid plan fixture: %v", err)
	}
	return plans[0]
}

func (p managementExplainPlan) rowsVisited() float64 {
	result := p.ActualRows * p.ActualLoops
	for _, child := range p.Plans {
		result += child.rowsVisited()
	}
	return result
}

func (p managementExplainPlan) usesIndex(name string) bool {
	if p.IndexName == name {
		return true
	}
	for _, child := range p.Plans {
		if child.usesIndex(name) {
			return true
		}
	}
	return false
}

func TestManagementReadsPostgresBoundedHistoryPlan(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	if err := db.AutoMigrate(&Channel{}, &RateSnapshot{}, &RateChangeLog{}); err != nil {
		t.Fatal(err)
	}
	// Twenty channels, ten current groups each, 2,000 historical changes per
	// group: 400,000 fake rows. No real station, account or credential is read.
	for _, query := range []string{
		`INSERT INTO channels (id, name, type, site_url, username, password_cipher) SELECT n, 'fixture-' || n, 'newapi', 'https://fixture.invalid', '', '' FROM generate_series(1,20) AS n`,
		`INSERT INTO rate_snapshots (channel_id, model_name, ratio) SELECT c, 'group-' || g, 2 FROM generate_series(1,20) AS c CROSS JOIN generate_series(1,10) AS g`,
		`INSERT INTO rate_change_logs (channel_id, model_name, old_ratio, new_ratio, changed_at)
		 SELECT c, 'group-' || g, 1.5, CASE WHEN n % 2 = 0 THEN 2 ELSE 1 END,
		 TIMESTAMPTZ '2026-01-01 00:00:00+00' + n * INTERVAL '1 second'
		 FROM generate_series(1,20) AS c CROSS JOIN generate_series(1,10) AS g CROSS JOIN generate_series(1,2000) AS n`,
		`ANALYZE channels`, `ANALYZE rate_snapshots`, `ANALYZE rate_change_logs`,
	} {
		if err := db.Exec(query).Error; err != nil {
			t.Fatal(err)
		}
	}
	recorder := &managementQueryRecorder{Interface: logger.Default.LogMode(logger.Silent)}
	if _, err := NewChannels(db.Session(&gorm.Session{Logger: recorder})).ListForManagement(); err != nil {
		t.Fatal(err)
	}
	managementSQL := recorder.sql
	if _, err := NewRates(db.Session(&gorm.Session{Logger: recorder})).ListLatestRatioChanges(0); err != nil {
		t.Fatal(err)
	}
	latestSQL := recorder.sql
	for _, tc := range []struct{ name, before, after string }{
		{"management", managementRateBaselineSQL, managementSQL},
		{"latest-rates", fmt.Sprintf(managementLatestRatesBaselineSQL, ""), latestSQL},
	} {
		if !strings.Contains(tc.after, "JOIN LATERAL") {
			t.Fatalf("did not capture production query: %s", tc.name)
		}
		before := managementExplainQuery(t, db, tc.before)
		after := managementExplainQuery(t, db, tc.after)
		if !after.Plan.usesIndex("idx_rate_change_latest_ratio") || after.Plan.rowsVisited()*10 >= before.Plan.rowsVisited() {
			t.Fatalf("%s did not bound history work: baseline rows=%.0f new rows=%.0f", tc.name, before.Plan.rowsVisited(), after.Plan.rowsVisited())
		}
		// Timing is reported, not a flaky CI assertion. Plan work is the stable
		// regression signal and must decrease by at least an order of magnitude.
		t.Logf("%s 400000-history fixture: baseline %.3fms / %.0f visited rows / %.0f buffers; indexed %.3fms / %.0f visited rows / %.0f buffers",
			tc.name, before.ExecutionTime, before.Plan.rowsVisited(), before.Plan.SharedHitBlocks+before.Plan.SharedReadBlocks,
			after.ExecutionTime, after.Plan.rowsVisited(), after.Plan.SharedHitBlocks+after.Plan.SharedReadBlocks)
	}
}
