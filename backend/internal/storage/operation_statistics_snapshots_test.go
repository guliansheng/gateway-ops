package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

func operationStatisticsSnapshotFixture() OperationStatisticsSnapshot {
	return OperationStatisticsSnapshot{
		RangeKey: "24h", SnapshotVersion: 1, SnapshotJSON: `{"complete":true,"amount":12.5}`,
		SnapshotAt: time.Date(2026, time.December, 1, 12, 30, 0, 123000000, time.UTC),
	}
}

func operationStatisticsSnapshotRow(row OperationStatisticsSnapshot) degradationSQLStep {
	return degradationSQLStep{
		contains: `FROM "operation_statistics_snapshots"`,
		columns:  []string{"id", "range_key", "snapshot_version", "snapshot_json", "snapshot_at"},
		rows:     [][]driver.Value{{int64(row.ID), row.RangeKey, int64(row.SnapshotVersion), row.SnapshotJSON, row.SnapshotAt}},
	}
}

func operationStatisticsPaddingJSON(size int) string {
	const prefix, suffix = `{"padding":"`, `"}`
	return prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
}

func TestOperationStatisticsSnapshotSchema(t *testing.T) {
	model, err := schema.Parse(&OperationStatisticsSnapshot{}, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		t.Fatal(err)
	}
	if model.Table != "operation_statistics_snapshots" || len(model.Fields) != 5 {
		t.Fatalf("unexpected snapshot model: %+v", model)
	}
	indexes := model.ParseIndexes()
	unique := false
	for _, index := range indexes {
		if index.Name == "idx_operation_statistics_range" && index.Class == "UNIQUE" && len(index.Fields) == 1 && index.Fields[0].Field.Name == "RangeKey" {
			unique = true
		}
	}
	if !unique {
		t.Fatal("one latest row per range is not enforced")
	}
	checks := model.ParseCheckConstraints()
	for _, name := range []string{"chk_operation_statistics_range", "chk_operation_statistics_version", "chk_operation_statistics_json", "chk_operation_statistics_time"} {
		if _, ok := checks[name]; !ok {
			t.Fatalf("missing AutoMigrate constraint %s", name)
		}
	}
	migration, err := os.ReadFile("../../migrations/0030_operation_statistics_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	for name, check := range checks {
		if !strings.Contains(string(migration), name+" CHECK ("+check.Constraint+")") {
			t.Fatalf("SQL migration differs from AutoMigrate constraint %s: %s", name, check.Constraint)
		}
	}
}

func TestOperationStatisticsSnapshotSaveRangesAndStrictNewerUpsert(t *testing.T) {
	for _, rangeKey := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		t.Run(rangeKey, func(t *testing.T) {
			row := operationStatisticsSnapshotFixture()
			row.RangeKey, row.ID = rangeKey, 987
			step := degradationSQLStep{contains: `INSERT INTO "operation_statistics_snapshots"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(7)}}}
			step.check = func(query string, args []driver.NamedValue) {
				normalized := channelStatisticsSnapshotSQL(query)
				for _, required := range []string{"on conflict (range_key) do update", "excluded.snapshot_at > operation_statistics_snapshots.snapshot_at"} {
					if !strings.Contains(normalized, required) {
						t.Fatalf("missing %s in %s", required, query)
					}
				}
				for _, arg := range args {
					if arg.Value == int64(987) {
						t.Fatal("caller-supplied primary key entered an upsert")
					}
				}
			}
			repo, _ := newDegradationSQL(t, step)
			if err := NewOperationStatisticsSnapshots(repo.db).Save(context.Background(), row); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOperationStatisticsSnapshotSaveRejectsInvalidBeforeSQL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*OperationStatisticsSnapshot)
	}{
		{"empty range", func(r *OperationStatisticsSnapshot) { r.RangeKey = "" }},
		{"unknown range", func(r *OperationStatisticsSnapshot) { r.RangeKey = "90d" }},
		{"range whitespace", func(r *OperationStatisticsSnapshot) { r.RangeKey = "today " }},
		{"range case", func(r *OperationStatisticsSnapshot) { r.RangeKey = "Today" }},
		{"zero version", func(r *OperationStatisticsSnapshot) { r.SnapshotVersion = 0 }},
		{"future version", func(r *OperationStatisticsSnapshot) { r.SnapshotVersion = 2 }},
		{"zero time", func(r *OperationStatisticsSnapshot) { r.SnapshotAt = time.Time{} }},
		{"before zero", func(r *OperationStatisticsSnapshot) { r.SnapshotAt = time.Time{}.Add(-time.Second) }},
		{"future time", func(r *OperationStatisticsSnapshot) { r.SnapshotAt = time.Now().Add(time.Hour) }},
		{"empty JSON", func(r *OperationStatisticsSnapshot) { r.SnapshotJSON = "" }},
		{"null JSON", func(r *OperationStatisticsSnapshot) { r.SnapshotJSON = "null" }},
		{"array JSON", func(r *OperationStatisticsSnapshot) { r.SnapshotJSON = "[]" }},
		{"scalar JSON", func(r *OperationStatisticsSnapshot) { r.SnapshotJSON = "1" }},
		{"invalid JSON", func(r *OperationStatisticsSnapshot) { r.SnapshotJSON = "{" }},
		{"invalid UTF8", func(r *OperationStatisticsSnapshot) { r.SnapshotJSON = "{\"value\":\"\xff\"}" }},
		{"oversized bytes", func(r *OperationStatisticsSnapshot) {
			r.SnapshotJSON = operationStatisticsPaddingJSON(MaxOperationStatisticsSnapshotBytes + 1)
		}},
		{"oversized unicode bytes", func(r *OperationStatisticsSnapshot) {
			r.SnapshotJSON = `{"value":"` + strings.Repeat("金", MaxOperationStatisticsSnapshotBytes/3+1) + `"}`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := operationStatisticsSnapshotFixture()
			tc.mutate(&row)
			repo, _ := newDegradationSQL(t)
			if err := NewOperationStatisticsSnapshots(repo.db).Save(context.Background(), row); err == nil {
				t.Fatal("invalid snapshot accepted")
			}
		})
	}
	row := operationStatisticsSnapshotFixture()
	row.SnapshotJSON = operationStatisticsPaddingJSON(MaxOperationStatisticsSnapshotBytes)
	repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `INSERT INTO "operation_statistics_snapshots"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}})
	if err := NewOperationStatisticsSnapshots(repo.db).Save(context.Background(), row); err != nil {
		t.Fatalf("exact byte cap rejected: %v", err)
	}
}

func TestOperationStatisticsSnapshotLoadBoundsOriginalTimeAndNoAgeLimit(t *testing.T) {
	want := operationStatisticsSnapshotFixture()
	want.ID = 17
	now := want.SnapshotAt.Add(400 * 24 * time.Hour)
	step := operationStatisticsSnapshotRow(want)
	step.check = func(query string, args []driver.NamedValue) {
		normalized := channelStatisticsSnapshotSQL(query)
		if strings.Contains(normalized, " join ") || strings.Contains(normalized, " for update") || !strings.HasPrefix(normalized, "select ") {
			t.Fatalf("not a single local read: %s", query)
		}
		channelStatisticsSnapshotCheckBound(t, query, args, `range_key\s*=`, want.RangeKey)
		channelStatisticsSnapshotCheckBound(t, query, args, `snapshot_at\s*>`, time.Time{})
		channelStatisticsSnapshotCheckBound(t, query, args, `snapshot_at\s*<=`, now)
		channelStatisticsSnapshotCheckBound(t, query, args, `octet_length\(snapshot_json\)\s+between\s+1\s+and`, int64(MaxOperationStatisticsSnapshotBytes))
		if !strings.Contains(normalized, "snapshot_version = 1") {
			t.Fatal("unsupported versions can enter Load")
		}
		if len(args) != 5 { // range, lower sentinel, now, byte cap, LIMIT
			t.Fatalf("unexpected extra age/configuration filter: %s %+v", query, args)
		}
	}
	repo, state := newDegradationSQL(t, step, step)
	for repeat := 0; repeat < 2; repeat++ {
		got, err := NewOperationStatisticsSnapshots(repo.db).Load(context.Background(), want.RangeKey, now)
		if err != nil || got == nil || !reflect.DeepEqual(*got, want) {
			t.Fatalf("load changed old complete projection/time: %+v %v", got, err)
		}
	}
	if state.commits != 0 || state.rollbacks != 0 {
		t.Fatal("single snapshot load unexpectedly opened a transaction")
	}
}

func TestOperationStatisticsSnapshotLoadRejectsInvalidKeyAndScannedRows(t *testing.T) {
	for _, key := range []string{"", "Today", "today ", "90d"} {
		repo, _ := newDegradationSQL(t)
		if row, err := NewOperationStatisticsSnapshots(repo.db).Load(context.Background(), key, time.Now()); err == nil || row != nil {
			t.Fatalf("invalid load key accepted: %s", key)
		}
	}
	repo, _ := newDegradationSQL(t)
	if row, err := NewOperationStatisticsSnapshots(repo.db).Load(context.Background(), "all", time.Time{}); err == nil || row != nil {
		t.Fatal("zero clock accepted")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*OperationStatisticsSnapshot)
	}{
		{"oversized", func(r *OperationStatisticsSnapshot) {
			r.SnapshotJSON = operationStatisticsPaddingJSON(MaxOperationStatisticsSnapshotBytes + 1)
		}},
		{"invalid JSON", func(r *OperationStatisticsSnapshot) { r.SnapshotJSON = `[]` }},
		{"version", func(r *OperationStatisticsSnapshot) { r.SnapshotVersion = 2 }},
		{"zero time", func(r *OperationStatisticsSnapshot) { r.SnapshotAt = time.Time{} }},
		{"future", func(r *OperationStatisticsSnapshot) { r.SnapshotAt = r.SnapshotAt.Add(time.Second) }},
		{"wrong range", func(r *OperationStatisticsSnapshot) { r.RangeKey = "today" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := operationStatisticsSnapshotFixture()
			now := row.SnapshotAt
			tc.mutate(&row)
			repo, _ := newDegradationSQL(t, operationStatisticsSnapshotRow(row))
			if got, err := NewOperationStatisticsSnapshots(repo.db).Load(context.Background(), "24h", now); err == nil || got != nil {
				t.Fatalf("invalid scanned row accepted: %+v %v", got, err)
			}
		})
	}
}

func TestOperationStatisticsSnapshotMissingAndDatabaseErrors(t *testing.T) {
	failure := errors.New("isolated snapshot database failure")
	for _, tc := range []struct {
		name string
		step degradationSQLStep
		want error
	}{
		{"missing", degradationSQLStep{contains: `FROM "operation_statistics_snapshots"`, columns: []string{"id"}}, nil},
		{"record not found", degradationSQLStep{contains: `FROM "operation_statistics_snapshots"`, err: gorm.ErrRecordNotFound}, nil},
		{"query failure", degradationSQLStep{contains: `FROM "operation_statistics_snapshots"`, err: failure}, failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t, tc.step)
			got, err := NewOperationStatisticsSnapshots(repo.db).Load(context.Background(), "24h", time.Now())
			if got != nil || !errors.Is(err, tc.want) {
				t.Fatalf("load=%+v error=%v", got, err)
			}
		})
	}
	repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `INSERT INTO "operation_statistics_snapshots"`, err: failure})
	if err := NewOperationStatisticsSnapshots(repo.db).Save(context.Background(), operationStatisticsSnapshotFixture()); !errors.Is(err, failure) {
		t.Fatalf("save swallowed database error: %v", err)
	}
}

// Add transaction option recording to the shared SQL fixture. No network or
// application database is used by these unit tests.
type operationStatisticsSQL struct {
	*degradationSQL
	begins []driver.TxOptions
}
type operationStatisticsConnector struct{ state *operationStatisticsSQL }
type operationStatisticsConn struct {
	*degradationConn
	state *operationStatisticsSQL
}

func (c operationStatisticsConnector) Connect(context.Context) (driver.Conn, error) {
	return &operationStatisticsConn{degradationConn: &degradationConn{state: c.state.degradationSQL}, state: c.state}, nil
}
func (c operationStatisticsConnector) Driver() driver.Driver { return degradationDriver{} }
func (c *operationStatisticsConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.state.begins = append(c.state.begins, options)
	return c.degradationConn.Begin()
}

func newOperationStatisticsSQL(t *testing.T, steps ...degradationSQLStep) (*Operations, *operationStatisticsSQL) {
	t.Helper()
	state := &operationStatisticsSQL{degradationSQL: &degradationSQL{t: t, steps: steps}}
	sqlDB := sql.OpenDB(operationStatisticsConnector{state: state})
	t.Cleanup(func() {
		_ = sqlDB.Close()
		if len(state.steps) != 0 {
			t.Errorf("%d SQL steps not consumed", len(state.steps))
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	return NewOperations(db), state
}

func operationStatisticsLocalSteps() []degradationSQLStep {
	return []degradationSQLStep{
		{contains: `FROM "operation_ledger_entries"`, columns: []string{"income_amount", "expense_amount", "net_amount", "account_purchase_amount", "upstream_recharge_amount", "entry_count"}, rows: [][]driver.Value{{float64(10), float64(30), float64(-20), float64(20), float64(10), int64(3)}}},
		{contains: `FROM "operation_ledger_entries"`, columns: []string{"direction", "category", "amount", "count"}, rows: [][]driver.Value{{"expense", "account_purchase", float64(20), int64(1)}, {"income", "other", float64(10), int64(1)}, {"expense", "upstream_recharge", float64(10), int64(1)}}},
		{contains: `FROM "local_accounts"`, columns: []string{"total_count", "ready_count", "deployed_count", "disabled_count", "unlinked_count", "purchase_cost", "active_purchase_cost", "expected_quota"}, rows: [][]driver.Value{{int64(4), int64(1), int64(1), int64(1), int64(2), float64(50), float64(40), float64(100)}}},
		{contains: `WITH financial_facts`, columns: []string{"digest"}, rows: [][]driver.Value{{"operation-statistics-v1:7:123:234:345:456"}}},
	}
}

func TestOperationStatisticsLocalUsesReadOnlyRepeatableReadBoundedProjections(t *testing.T) {
	since := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	until := since.Add(24 * time.Hour)
	for _, all := range []bool{false, true} {
		t.Run(fmt.Sprintf("all=%v", all), func(t *testing.T) {
			start := since
			if all {
				start = time.Time{}
			}
			steps := operationStatisticsLocalSteps()
			for index := 0; index < 2; index++ {
				steps[index].check = func(query string, args []driver.NamedValue) {
					if !start.IsZero() {
						channelStatisticsSnapshotCheckBound(t, query, args, `occurred_at\s*>=`, start)
					} else if strings.Contains(query, "occurred_at >=") {
						t.Fatal("all-time summary has a lower time bound")
					}
					channelStatisticsSnapshotCheckBound(t, query, args, `occurred_at\s*<`, until)
				}
			}
			steps[2].check = func(query string, _ []driver.NamedValue) {
				query = strings.ToLower(query)
				for _, forbidden := range []string{"local.*", "identifier", "notes", "password", "token", " join ", " where "} {
					if strings.Contains(query, forbidden) {
						t.Fatalf("pool summary scans identifiers, joins, or applies range/filter: %s", query)
					}
				}
				if !strings.Contains(query, "sum(purchase_cost)") || !strings.Contains(query, "status not in ('retired')") {
					t.Fatalf("pool summary changed existing global definition: %s", query)
				}
			}
			steps[3].check = func(query string, args []driver.NamedValue) {
				query = strings.ToLower(query)
				for _, forbidden := range []string{"string_agg", "array_agg", "updated_at", "max(", "description", "identifier", "notes", "password", "token", " where "} {
					if strings.Contains(query, forbidden) {
						t.Fatalf("global revision is lossy, unbounded, sensitive or range-limited: %s", query)
					}
				}
				if len(args) != 0 || !strings.Contains(query, "md5(jsonb_build_array(") || strings.Count(query, "sum(") != 4 || !strings.Contains(query, "from local_accounts") || !strings.Contains(query, "from operation_ledger_entries") {
					t.Fatalf("revision does not digest complete global financial facts: %s", query)
				}
			}
			repo, state := newOperationStatisticsSQL(t, steps...)
			got, err := repo.ReadStatisticsLocal(context.Background(), start, until)
			if err != nil || got.Ledger.NetAmount != -20 || len(got.Breakdown) != 3 || got.LocalPool.PurchaseCost != 50 || got.LocalPool.ExpectedQuota != 100 || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(got.Revision) {
				t.Fatalf("local projection=%+v error=%v", got, err)
			}
			if len(state.begins) != 1 || state.begins[0].Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) || !state.begins[0].ReadOnly || state.commits != 1 || state.rollbacks != 0 {
				t.Fatalf("not one read-only repeatable-read commit: %+v commits=%d rollbacks=%d", state.begins, state.commits, state.rollbacks)
			}
		})
	}
}

func TestOperationStatisticsLocalFailuresRollbackAndReturnNoPartialProjection(t *testing.T) {
	failure := errors.New("isolated local projection failure")
	for failAt := 0; failAt < 4; failAt++ {
		t.Run(fmt.Sprintf("query=%d", failAt), func(t *testing.T) {
			steps := operationStatisticsLocalSteps()[:failAt+1]
			steps[failAt].err = failure
			repo, state := newOperationStatisticsSQL(t, steps...)
			got, err := repo.ReadStatisticsLocal(context.Background(), time.Time{}, time.Time{})
			if !errors.Is(err, failure) || !reflect.DeepEqual(got, OperationStatisticsLocal{}) || state.rollbacks != 1 || state.commits != 0 {
				t.Fatalf("partial/failed local projection escaped: %+v error=%v rollback=%d", got, err, state.rollbacks)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	repo, _ := newOperationStatisticsSQL(t)
	if got, err := repo.ReadStatisticsLocal(ctx, time.Time{}, time.Time{}); !errors.Is(err, context.Canceled) || !reflect.DeepEqual(got, OperationStatisticsLocal{}) {
		t.Fatalf("canceled call=%+v error=%v", got, err)
	}
}

// Integration tests opt in only through this explicit disposable-database URL.
// The shared fixture creates a fresh schema and never reads production settings.
func TestOperationStatisticsSnapshotsPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	migration, err := os.ReadFile("../../migrations/0030_operation_statistics_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("SQL migration attempt %d: %v", attempt, err)
		}
		if err := db.AutoMigrate(&OperationStatisticsSnapshot{}); err != nil {
			t.Fatalf("AutoMigrate attempt %d: %v", attempt, err)
		}
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	store := NewOperationStatisticsSnapshots(db)
	row := operationStatisticsSnapshotFixture()
	row.SnapshotAt = now.Add(-400 * 24 * time.Hour)
	if err := store.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{row.SnapshotAt.Add(-time.Second), row.SnapshotAt} {
		older := row
		older.SnapshotAt, older.SnapshotJSON = at, `{"should_not_win":true}`
		if err := store.Save(ctx, older); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.Load(ctx, row.RangeKey, now)
	if err != nil || got == nil || got.SnapshotJSON != row.SnapshotJSON || !got.SnapshotAt.Equal(row.SnapshotAt) {
		t.Fatalf("older/equal write or age discarded original: %+v error=%v", got, err)
	}
	for _, rangeKey := range []string{"today", "yesterday", "24h", "7d", "30d", "all"} {
		for sequence := 0; sequence < 3; sequence++ {
			candidate := row
			candidate.RangeKey, candidate.SnapshotAt = rangeKey, now.Add(time.Duration(sequence-10)*time.Second)
			candidate.SnapshotJSON = fmt.Sprintf(`{"range":%q,"sequence":%d}`, rangeKey, sequence)
			if err := store.Save(ctx, candidate); err != nil {
				t.Fatal(err)
			}
		}
	}
	var count int64
	if err := db.Model(&OperationStatisticsSnapshot{}).Count(&count).Error; err != nil || count != 6 {
		t.Fatalf("latest-per-range capacity=%d error=%v", count, err)
	}
	var workers sync.WaitGroup
	errorsCh := make(chan error, 12)
	for index := 0; index < 12; index++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			candidate := row
			candidate.RangeKey, candidate.SnapshotAt = "today", now.Add(time.Duration(index-100)*time.Millisecond)
			candidate.SnapshotJSON = fmt.Sprintf(`{"winner":%d}`, index)
			errorsCh <- store.Save(ctx, candidate)
		}(index)
	}
	workers.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got, err := store.Load(ctx, "today", now); err != nil || got == nil || got.SnapshotJSON != `{"winner":11}` {
		t.Fatalf("concurrent latest writer did not win: %+v error=%v", got, err)
	}
	if got, err := store.Load(ctx, "today", now.Add(-time.Second)); err != nil || got != nil {
		t.Fatalf("Load exposed future relative to caller clock: %+v error=%v", got, err)
	}
	for _, tc := range []struct {
		name, payload string
		version       int
		at            time.Time
	}{
		{"invalid range", `{}`, 1, now.Add(-time.Second)},
		{"today", `[]`, 1, now.Add(-time.Second)},
		{"today", `null`, 1, now.Add(-time.Second)},
		{"today", `{`, 1, now.Add(-time.Second)},
		{"today", operationStatisticsPaddingJSON(MaxOperationStatisticsSnapshotBytes + 1), 1, now.Add(-time.Second)},
		{"today", `{}`, 2, now.Add(-time.Second)},
		{"today", `{}`, 1, time.Time{}},
		{"today", `{}`, 1, now.Add(time.Hour)},
	} {
		if err := db.Exec("INSERT INTO operation_statistics_snapshots (range_key,snapshot_version,snapshot_json,snapshot_at) VALUES (?,?,?,?) ON CONFLICT (range_key) DO UPDATE SET snapshot_version=EXCLUDED.snapshot_version,snapshot_json=EXCLUDED.snapshot_json,snapshot_at=EXCLUDED.snapshot_at", tc.name, tc.version, tc.payload, tc.at).Error; err == nil {
			t.Fatalf("database accepted invalid snapshot: range=%s version=%d bytes=%d at=%v", tc.name, tc.version, len(tc.payload), tc.at)
		}
	}
	boundary := row
	boundary.RangeKey, boundary.SnapshotAt, boundary.SnapshotJSON = "all", now.Add(-time.Millisecond), operationStatisticsPaddingJSON(MaxOperationStatisticsSnapshotBytes)
	if err := store.Save(ctx, boundary); err != nil {
		t.Fatalf("exact 1MiB payload rejected: %v", err)
	}
}

func TestOperationStatisticsSnapshotsAutoMigratePostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	migration, err := os.ReadFile("../../migrations/0030_operation_statistics_snapshots.sql")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := db.AutoMigrate(&OperationStatisticsSnapshot{}); err != nil {
			t.Fatalf("AutoMigrate-first attempt %d: %v", attempt, err)
		}
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("SQL after AutoMigrate attempt %d: %v", attempt, err)
		}
	}
	for _, column := range []string{"range_key", "snapshot_version", "snapshot_json", "snapshot_at"} {
		if !db.Migrator().HasColumn(&OperationStatisticsSnapshot{}, column) {
			t.Fatalf("AutoMigrate did not create column %s", column)
		}
	}
	if err := db.Exec("INSERT INTO operation_statistics_snapshots (range_key,snapshot_version,snapshot_json,snapshot_at) VALUES ('all',1,'[]',CURRENT_TIMESTAMP)").Error; err == nil {
		t.Fatal("AutoMigrate-first schema did not enforce object JSON")
	}
}

func TestOperationStatisticsLocalPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	if err := db.AutoMigrate(&OperationLedgerEntry{}, &LocalAccount{}); err != nil {
		t.Fatal(err)
	}
	empty, err := NewOperations(db).ReadStatisticsLocal(context.Background(), time.Time{}, time.Time{})
	if err != nil || empty.Ledger != (LedgerSummary{}) || empty.LocalPool != (LocalAccountSummary{}) || len(empty.Breakdown) != 0 || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(empty.Revision) {
		t.Fatalf("empty consistent local projection=%+v error=%v", empty, err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	since, until := now.Add(-time.Hour), now
	ledger := []OperationLedgerEntry{
		{Direction: "expense", Category: "other", Amount: 1000, Description: "private earlier", OccurredAt: since.Add(-time.Microsecond)},
		{Direction: "income", Category: "other", Amount: 10, Description: "private income", OccurredAt: since},
		{Direction: "expense", Category: "account_purchase", Amount: 30, Description: "private purchase", OccurredAt: until.Add(-time.Microsecond)},
		{Direction: "income", Category: "other", Amount: 900, Description: "private upper boundary", OccurredAt: until},
	}
	if err := db.Create(&ledger).Error; err != nil {
		t.Fatal(err)
	}
	stationID, externalID := uint(8), int64(9)
	accounts := []LocalAccount{
		{Name: "private ready", Identifier: "private-ready@example.invalid", Platform: "fixture", Status: "ready", PurchaseCost: 10, ExpectedQuota: 100, PurchasedAt: now.Add(-time.Hour)},
		{Name: "private deployed", Identifier: "private-deployed@example.invalid", Platform: "fixture", Status: "deployed", PurchaseCost: 20, ExpectedQuota: 200, PurchasedAt: now.Add(-time.Hour), RelayStationID: &stationID, RelayAccountExternalID: &externalID},
		{Name: "private retired", Identifier: "private-retired@example.invalid", Platform: "fixture", Status: "retired", PurchaseCost: 30, ExpectedQuota: 300, PurchasedAt: now.Add(-time.Hour)},
		{Name: "private disabled", Identifier: "private-disabled@example.invalid", Platform: "fixture", Status: "disabled", PurchaseCost: 40, ExpectedQuota: 400, PurchasedAt: now.Add(-time.Hour), RelayStationID: &stationID},
	}
	if err := db.Create(&accounts).Error; err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	operations := NewOperations(db)
	read := func() OperationStatisticsLocal {
		t.Helper()
		result, err := operations.ReadStatisticsLocal(ctx, since, until)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	initial := read()
	if initial.Ledger.IncomeAmount != 10 || initial.Ledger.ExpenseAmount != 30 || initial.Ledger.NetAmount != -20 || initial.Ledger.EntryCount != 2 || len(initial.Breakdown) != 2 {
		t.Fatalf("[since,until) or negative-net semantics changed: %+v", initial)
	}
	wantPool := LocalAccountSummary{TotalCount: 4, ReadyCount: 1, DeployedCount: 1, DisabledCount: 1, UnlinkedCount: 3, PurchaseCost: 100, ActivePurchaseCost: 70, ExpectedQuota: 700}
	if initial.LocalPool != wantPool || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(initial.Revision) {
		t.Fatalf("global pool/revision=%+v", initial)
	}
	all, err := operations.ReadStatisticsLocal(ctx, time.Time{}, time.Time{})
	if err != nil || all.Ledger.EntryCount != 4 || all.Ledger.IncomeAmount != 910 || all.Ledger.ExpenseAmount != 1030 || all.Revision != initial.Revision {
		t.Fatalf("all-history or global range-independent revision failed: %+v error=%v", all, err)
	}
	assertChanged := func(previous string, change func() error) OperationStatisticsLocal {
		t.Helper()
		if err := change(); err != nil {
			t.Fatal(err)
		}
		result := read()
		if result.Revision == previous {
			t.Fatal("financial mutation did not change revision")
		}
		return result
	}
	// Non-max rows, edits outside this window and unchanged updated_at all count.
	changed := assertChanged(initial.Revision, func() error {
		return db.Exec("UPDATE operation_ledger_entries SET amount = amount + 1 WHERE id = ?", ledger[0].ID).Error
	})
	if changed.Ledger != initial.Ledger {
		t.Fatal("outside-window fixture unexpectedly changed the displayed interval")
	}
	changed = assertChanged(changed.Revision, func() error {
		return db.Exec("UPDATE operation_ledger_entries SET category='upstream_recharge' WHERE id=?", ledger[2].ID).Error
	})
	changed = assertChanged(changed.Revision, func() error {
		return db.Exec("UPDATE local_accounts SET purchase_cost=purchase_cost+1 WHERE id=?", accounts[0].ID).Error
	})
	// Swap values without changing any aggregate or timestamp: full-fact digest
	// still observes the edit, rather than relying on count/max or total sums.
	changed = assertChanged(changed.Revision, func() error {
		return db.Exec("UPDATE local_accounts SET expected_quota=CASE WHEN id=? THEN 200 ELSE 100 END WHERE id IN (?,?)", accounts[0].ID, accounts[0].ID, accounts[1].ID).Error
	})
	beforeMetadata := changed.Revision
	if err := db.Exec("UPDATE operation_ledger_entries SET description='other private metadata' WHERE id=?", ledger[0].ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE local_accounts SET name='renamed',identifier='changed@example.invalid',notes='private' WHERE id=?", accounts[0].ID).Error; err != nil {
		t.Fatal(err)
	}
	if got := read(); got.Revision != beforeMetadata {
		t.Fatal("display-neutral private metadata unexpectedly invalidated revision")
	}
	changed = assertChanged(beforeMetadata, func() error { return db.Delete(&ledger[0]).Error })
	inserted := OperationLedgerEntry{Direction: "expense", Category: "other", Amount: 5, Description: "new private", OccurredAt: since}
	changed = assertChanged(changed.Revision, func() error { return db.Create(&inserted).Error })
	changed = assertChanged(changed.Revision, func() error { return db.Delete(&accounts[0]).Error })
	// A write committed between the first summary and the following queries must
	// not mix versions inside this read-only repeatable-read transaction.
	beforeConcurrent := changed
	callbackName := "operation_statistics_test_concurrent_writer"
	var once sync.Once
	if err := db.Callback().Row().After("gorm:row").Register(callbackName, func(query *gorm.DB) {
		if !strings.Contains(query.Statement.SQL.String(), "AS income_amount") {
			return
		}
		once.Do(func() {
			err := db.Transaction(func(write *gorm.DB) error {
				if err := write.Exec("UPDATE operation_ledger_entries SET amount=amount+7 WHERE id=?", inserted.ID).Error; err != nil {
					return err
				}
				return write.Exec("UPDATE local_accounts SET purchase_cost=purchase_cost+9 WHERE id=?", accounts[1].ID).Error
			})
			if err != nil {
				query.AddError(err)
			}
		})
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Row().Remove(callbackName) })
	duringConcurrent := read()
	if !reflect.DeepEqual(duringConcurrent, beforeConcurrent) {
		t.Fatalf("local read mixed committed versions: before=%+v during=%+v", beforeConcurrent, duringConcurrent)
	}
	afterConcurrent := read()
	if afterConcurrent.Revision == beforeConcurrent.Revision || afterConcurrent.Ledger.ExpenseAmount != beforeConcurrent.Ledger.ExpenseAmount+7 || afterConcurrent.LocalPool.PurchaseCost != beforeConcurrent.LocalPool.PurchaseCost+9 {
		t.Fatalf("committed local edits not visible on next read: %+v", afterConcurrent)
	}
}
