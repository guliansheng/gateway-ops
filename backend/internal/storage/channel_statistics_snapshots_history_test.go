package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestChannelStatisticsSnapshotHistoryLoadIsLocalBoundedAndConfigurationScoped(t *testing.T) {
	want := channelStatisticsSnapshotFixture()
	want.ConfigurationHash = strings.Repeat("cd", 32)
	now := want.SnapshotAt.Add(7 * 24 * time.Hour)
	step := channelStatisticsSnapshotRow(want)
	step.check = func(query string, args []driver.NamedValue) {
		sql := channelStatisticsSnapshotSQL(query)
		if !strings.HasPrefix(sql, "select ") || strings.Contains(sql, "join ") || strings.Contains(sql, "for update") || regexp.MustCompile(`\bsnapshot_at\s*>\s*\$`).MatchString(sql) {
			t.Fatalf("history read was not a local age-independent read: %s", query)
		}
		channelStatisticsSnapshotCheckBound(t, query, args, `range_key\s*=`, want.RangeKey)
		channelStatisticsSnapshotCheckBound(t, query, args, `configuration_hash\s*=`, want.ConfigurationHash)
		channelStatisticsSnapshotCheckBound(t, query, args, `snapshot_at\s*<=`, now)
		channelStatisticsSnapshotCheckBound(t, query, args, `octet_length\(snapshot_json\)\s+between\s+1\s+and`, int64(MaxChannelStatisticsSnapshotBytes))
		channelStatisticsSnapshotCheckBound(t, query, args, `limit`, int64(64))
		if !strings.Contains(sql, "configuration_hash = ''") || !regexp.MustCompile(`order by snapshot_at desc\s*,\s*id desc`).MatchString(sql) || !strings.Contains(sql, "snapshot_version = 1") {
			t.Fatalf("history lost legacy fallback/version/newest ordering: %s", query)
		}
	}
	repo, state := newDegradationSQL(t, step)
	got, err := NewChannelStatisticsSnapshots(repo.db).LoadHistory(context.Background(), want.RangeKey, want.ConfigurationHash, now, 64)
	if err != nil || !reflect.DeepEqual(got, []ChannelStatisticsSnapshot{want}) || state.commits != 0 || state.rollbacks != 0 {
		t.Fatalf("history changed payload/time or used a transaction: %+v %v", got, err)
	}
}

func TestChannelStatisticsSnapshotHistoryRejectsInvalidKeysAndBudgetsBeforeSQL(t *testing.T) {
	key := channelStatisticsSnapshotFixture()
	for _, tc := range []struct {
		rangeKey, hash string
		now            time.Time
		limit          int
	}{
		{"90d", key.ScopeHash, key.SnapshotAt, 64},
		{"today", "", key.SnapshotAt, 64},
		{"today", strings.Repeat("z", 64), key.SnapshotAt, 64},
		{"today", key.ScopeHash, time.Time{}, 64},
		{"today", key.ScopeHash, key.SnapshotAt, 0},
		{"today", key.ScopeHash, key.SnapshotAt, 65},
	} {
		repo, _ := newDegradationSQL(t)
		rows, err := NewChannelStatisticsSnapshots(repo.db).LoadHistory(context.Background(), tc.rangeKey, tc.hash, tc.now, tc.limit)
		if rows != nil || err == nil {
			t.Fatalf("invalid history key accepted: %+v %v", tc, err)
		}
	}
	for _, hash := range []string{"short", strings.Repeat("z", 64)} {
		repo, _ := newDegradationSQL(t)
		row := key
		row.ConfigurationHash = hash
		if err := NewChannelStatisticsSnapshots(repo.db).Save(context.Background(), row); err == nil {
			t.Fatalf("save accepted invalid stable identity %q", hash)
		}
	}
}

func TestChannelStatisticsSnapshotHistoryByteGuardAndDatabaseErrors(t *testing.T) {
	row := channelStatisticsSnapshotFixture()
	row.SnapshotJSON = strings.Repeat("x", MaxChannelStatisticsSnapshotBytes+1)
	repo, _ := newDegradationSQL(t, channelStatisticsSnapshotRow(row))
	if rows, err := NewChannelStatisticsSnapshots(repo.db).LoadHistory(context.Background(), row.RangeKey, row.ScopeHash, row.SnapshotAt, 64); rows != nil || err == nil {
		t.Fatal("oversized history escaped byte cap")
	}
	queryErr := errors.New("isolated history DB failure")
	repo, _ = newDegradationSQL(t, degradationSQLStep{contains: `FROM "channel_statistics_snapshots"`, err: queryErr})
	if rows, err := NewChannelStatisticsSnapshots(repo.db).LoadHistory(context.Background(), row.RangeKey, row.ScopeHash, row.SnapshotAt, 64); rows != nil || !errors.Is(err, queryErr) {
		t.Fatalf("history masked DB failure: %v", err)
	}
}
