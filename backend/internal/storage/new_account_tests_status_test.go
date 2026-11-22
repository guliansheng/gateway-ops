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

func newAccountStatusSQLStep(t *testing.T, table string, stationID int64, rows [][]driver.Value) degradationSQLStep {
	t.Helper()
	columns := []string{"account_external_id", "id", "status", "model", "updated_at", "finished_at"}
	if table == "account_degradation_tasks" {
		columns = append(columns, "result_id")
	}
	projection := `SELECT "` + strings.Join(columns, `","`) + `" FROM "` + table + `" WHERE station_id = $1`
	return degradationSQLStep{
		contains: `FROM "` + table + `"`, columns: columns, rows: rows,
		check: func(query string, args []driver.NamedValue) {
			if query != projection || len(args) != 1 || args[0].Value != stationID {
				t.Fatalf("status query must be one scoped metadata-only SELECT: %s args=%v", query, args)
			}
		},
	}
}

func TestNewAccountTestsStatusBulkProjectionPreservesAllStates(t *testing.T) {
	now := time.Date(2026, 11, 14, 8, 0, 0, 0, time.UTC)
	states := []string{"pending", "running", "completed", "failed", "skipped", "cancelled"}
	var degradationRows, cacheRows [][]driver.Value
	for i, status := range states {
		var finished driver.Value
		if i >= 2 {
			finished = now
		}
		resultID := int64(0)
		if status == "completed" {
			resultID = 501
		}
		degradationRows = append(degradationRows, []driver.Value{int64(11 + i), int64(51 + i), status, "quality-model", now, finished, resultID})
		cacheRows = append(cacheRows, []driver.Value{int64(11 + i), int64(61 + i), status, "cache-model", now, finished})
	}
	degradationRows = append(degradationRows, []driver.Value{int64(77), int64(57), "skipped", "", now, now, int64(0)})
	const largeExternalID int64 = 9007199254740993
	cacheRows = append(cacheRows, []driver.Value{largeExternalID, int64(67), "pending", "cache-only", now, nil})
	repo, sql := newDegradationSQL(t,
		newAccountStatusSQLStep(t, "account_degradation_tasks", 42, degradationRows),
		newAccountStatusSQLStep(t, "account_cache_tasks", 42, cacheRows),
	)
	status, err := repo.NewAccountTestsStatus(context.Background(), 42)
	if err != nil || len(status) != 8 {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	for i, state := range states {
		entry := status[fmt.Sprint(11+i)]
		if entry.Degradation == nil || entry.Cache == nil {
			t.Fatalf("independent task types not merged: %+v", entry)
		}
		for _, task := range []*NewAccountTestTaskStatus{entry.Degradation, entry.Cache} {
			if task.Status != state || !task.UpdatedAt.Equal(now) || (task.FinishedAt == nil) != (i < 2) {
				t.Fatalf("task state changed during read: %+v", task)
			}
		}
		if entry.Degradation.ID != uint(51+i) || entry.Cache.ID != uint(61+i) || entry.Degradation.Model != "quality-model" || entry.Cache.Model != "cache-model" || entry.Cache.ResultID != 0 {
			t.Fatalf("wrong task metadata: %+v", entry)
		}
		if (entry.Degradation.ResultID == 501) != (state == "completed") {
			t.Fatalf("quality result reference lost: %+v", entry.Degradation)
		}
	}
	if status["77"].Degradation == nil || status["77"].Cache != nil || status["9007199254740993"].Cache == nil || status["9007199254740993"].Degradation != nil {
		t.Fatalf("nonexistent task or imprecise external ID in map: %+v", status)
	}
	if sql.commits != 0 || sql.rollbacks != 0 {
		t.Fatal("polling must not open a write transaction")
	}
}

func TestNewAccountTestsStatusEmptyScopeAndReadErrors(t *testing.T) {
	t.Run("empty scope stays a nonnil empty map", func(t *testing.T) {
		repo, _ := newDegradationSQL(t,
			newAccountStatusSQLStep(t, "account_degradation_tasks", 999, nil),
			newAccountStatusSQLStep(t, "account_cache_tasks", 999, nil),
		)
		status, err := repo.NewAccountTestsStatus(context.Background(), 999)
		if err != nil || status == nil || len(status) != 0 {
			t.Fatalf("status=%+v err=%v", status, err)
		}
	})
	queryErr := errors.New("fixture status read failed")
	for _, table := range []string{"account_degradation_tasks", "account_cache_tasks"} {
		t.Run(table+" read failure returns no partial summary", func(t *testing.T) {
			failed := newAccountStatusSQLStep(t, table, 42, nil)
			failed.err = queryErr
			steps := []degradationSQLStep{failed}
			if table == "account_cache_tasks" {
				steps = append([]degradationSQLStep{newAccountStatusSQLStep(t, "account_degradation_tasks", 42, [][]driver.Value{{int64(11), int64(51), "completed", "quality-model", time.Now(), time.Now(), int64(501)}})}, steps...)
			}
			repo, _ := newDegradationSQL(t, steps...)
			status, err := repo.NewAccountTestsStatus(context.Background(), 42)
			if !errors.Is(err, queryErr) || status != nil {
				t.Fatalf("status=%+v err=%v", status, err)
			}
		})
	}
}

func TestNewAccountCacheLatestIncludesActiveTerminalOrNull(t *testing.T) {
	for _, status := range []string{"", "pending", "running", "completed", "failed", "skipped", "cancelled"} {
		name := status
		if name == "" {
			name = "missing task is null"
		}
		t.Run(name, func(t *testing.T) {
			step := degradationSQLStep{
				contains: `FROM "account_cache_tasks"`,
				columns:  []string{"id", "station_id", "account_external_id", "status", "model", "finished_at"},
				check: func(query string, args []driver.NamedValue) {
					if strings.Contains(query, "finished_at IS NOT NULL") || !strings.Contains(query, "station_id = $1 AND account_external_id = $2") || len(args) < 2 || args[0].Value != int64(42) || args[1].Value != int64(11) {
						t.Fatalf("latest excluded active tasks or lost scope: %s args=%v", query, args)
					}
				},
			}
			var finished driver.Value
			if status != "" && status != "pending" && status != "running" {
				finished = time.Now()
			}
			if status != "" {
				step.rows = [][]driver.Value{{int64(61), int64(42), int64(11), status, "cache-model", finished}}
			}
			repo, _ := newDegradationSQL(t,
				degradationSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(42)}}}, step,
			)
			task, err := repo.LatestNewAccountCacheTask(context.Background(), 42, 11)
			if err != nil {
				t.Fatal(err)
			}
			if status == "" {
				if task != nil {
					t.Fatal("missing task must retain nil compatibility")
				}
				return
			}
			if task == nil || task.Status != status || task.ID != 61 || (task.FinishedAt == nil) != (finished == nil) {
				t.Fatalf("existing task suppressed or mutated: %+v", task)
			}
		})
	}
}
