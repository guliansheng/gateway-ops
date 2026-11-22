package relay

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"
)

func TestNewAccountCacheLatestActiveReadsStoredTaskWithoutProvider(t *testing.T) {
	for _, status := range []string{"pending", "running"} {
		t.Run(status, func(t *testing.T) {
			repo, _ := newDegradationRunSQL(t,
				degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
				degradationRunSQLStep{
					contains: `FROM "account_cache_tasks"`, columns: []string{"id", "station_id", "account_external_id", "status", "model", "result_json", "finished_at"},
					rows: [][]driver.Value{{int64(7), int64(1), int64(11), status, "cache-model", "", nil}},
					check: func(_ context.Context, query string, _ []driver.NamedValue) {
						if strings.Contains(query, "finished_at IS NOT NULL") {
							t.Fatal("active tasks still hidden by latest")
						}
					},
				},
			)
			// No cipher, transport, worker or station credentials are available.
			s := &Service{stations: repo}
			view, err := s.LatestNewAccountCacheResult(context.Background(), 1, 11)
			if err != nil || view == nil || view.Status != status || view.Model != "cache-model" || view.Result != nil || view.FinishedAt != nil {
				t.Fatalf("active stored task lost: %+v err=%v", view, err)
			}
		})
	}
}

func TestNewAccountTestsStatusOnlyReadsTaskTablesWithoutProvider(t *testing.T) {
	now := time.Now().UTC()
	repo, sql := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `FROM "account_degradation_tasks"`, columns: []string{"account_external_id", "id", "status", "model", "updated_at", "finished_at", "result_id"}, rows: [][]driver.Value{{int64(11), int64(7), "completed", "quality-model", now, now, int64(71)}}},
		degradationRunSQLStep{contains: `FROM "account_cache_tasks"`, columns: []string{"account_external_id", "id", "status", "model", "updated_at", "finished_at"}, rows: [][]driver.Value{{int64(11), int64(8), "running", "cache-model", now, nil}}},
	)
	s := &Service{stations: repo}
	status, err := s.NewAccountTestsStatus(context.Background(), 1)
	if err != nil || len(status) != 1 || status["11"].Degradation == nil || status["11"].Cache == nil || status["11"].Degradation.ResultID != 71 || status["11"].Cache.Status != "running" {
		t.Fatalf("invalid read-only summary: %+v err=%v", status, err)
	}
	if sql.commits != 0 || sql.rollbacks != 0 {
		t.Fatal("status triggered a write transaction")
	}
}
