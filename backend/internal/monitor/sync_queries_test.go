package monitor

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// DryRun plus disabled ping verifies scheduling query selection without ever
// connecting to a database or constructing an upstream/notification service.
func TestSyncSelectsOnlyOneChannelList(t *testing.T) {
	for _, includeDisabled := range []bool{false, true} {
		for _, scope := range []syncScope{syncBalance, syncRate, syncBalance | syncRate} {
			db, err := gorm.Open(postgres.Open("host=127.0.0.1 user=fixture dbname=fixture sslmode=disable"), &gorm.Config{DryRun: true, DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			var queries []string
			if err := db.Callback().Query().After("gorm:query").Register("test:capture_channel_reads", func(tx *gorm.DB) {
				queries = append(queries, tx.Statement.SQL.String())
			}); err != nil {
				t.Fatal(err)
			}
			service := NewService(storage.NewChannels(db), nil, nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			got := service.sync(context.Background(), includeDisabled, scope)
			_ = sqlDB.Close()
			if got != (SyncAllResult{}) || len(queries) != 1 || !strings.Contains(queries[0], `"channels"."deleted_at" IS NULL`) {
				t.Fatalf("sync performed redundant/all channel reads: %v (%v)", queries, got)
			}
			if strings.Contains(queries[0], "monitor_enabled") == includeDisabled {
				t.Fatalf("monitor-enabled selection changed: includeDisabled=%v SQL=%s", includeDisabled, queries[0])
			}
		}
	}
}
