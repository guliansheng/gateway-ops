package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestChannelIncomeTotalsAtQueryScopeAndBounds(t *testing.T) {
	since := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	until := since.Add(24 * time.Hour)
	for _, tc := range []struct {
		name         string
		since, until time.Time
	}{
		{name: "inclusive interval", since: since, until: until},
		{name: "unbounded all"},
		{name: "since only", since: since},
		{name: "until only", until: until},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := newDegradationSQL(t, degradationSQLStep{
				contains: `FROM "operation_ledger_entries"`,
				columns:  []string{"channel_id", "amount"},
				rows:     [][]driver.Value{{int64(7), 25.75}, {int64(8), 4.5}},
				check: func(query string, args []driver.NamedValue) {
					sql := channelStatisticsSnapshotSQL(query)
					for _, required := range []string{"select channel_id, coalesce(sum(amount), 0) as amount", "channel_id is not null", "channel_id > 0", "direction =", "currency =", "group by channel_id"} {
						if !strings.Contains(sql, required) {
							t.Fatalf("income aggregate missing %q: %s", required, query)
						}
					}
					for _, forbidden := range []string{"category", "source", "relay_station_id", " join ", "multiplier"} {
						if strings.Contains(sql, forbidden) {
							t.Fatalf("income aggregate unexpectedly uses %q: %s", forbidden, query)
						}
					}
					wantArgs := []any{"income", "CNY"}
					if !tc.since.IsZero() {
						channelStatisticsSnapshotCheckBound(t, query, args, `occurred_at\s*>=`, tc.since)
						wantArgs = append(wantArgs, tc.since)
					} else if strings.Contains(sql, "occurred_at >=") {
						t.Fatalf("zero since constrained income: %s", query)
					}
					if !tc.until.IsZero() {
						channelStatisticsSnapshotCheckBound(t, query, args, `occurred_at\s*<=`, tc.until)
						wantArgs = append(wantArgs, tc.until)
					} else if strings.Contains(sql, "occurred_at <=") {
						t.Fatalf("zero until constrained income: %s", query)
					}
					gotArgs := make([]any, len(args))
					for i := range args {
						gotArgs[i] = args[i].Value
					}
					if !reflect.DeepEqual(gotArgs, wantArgs) {
						t.Fatalf("income filters=%v want=%v", gotArgs, wantArgs)
					}
				},
			})
			got, err := NewOperations(repo.db).ChannelIncomeTotalsAt(context.Background(), tc.since, tc.until)
			if err != nil || !reflect.DeepEqual(got, map[uint]float64{7: 25.75, 8: 4.5}) {
				t.Fatalf("income totals=%v err=%v", got, err)
			}
		})
	}
}

func TestChannelIncomeTotalsAtEmptyAndErrors(t *testing.T) {
	t.Run("empty result", func(t *testing.T) {
		repo, _ := newDegradationSQL(t, degradationSQLStep{
			contains: `FROM "operation_ledger_entries"`,
			columns:  []string{"channel_id", "amount"},
		})
		got, err := NewOperations(repo.db).ChannelIncomeTotalsAt(context.Background(), time.Time{}, time.Time{})
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("empty income totals=%v err=%v", got, err)
		}
	})
	t.Run("query error", func(t *testing.T) {
		wantErr := errors.New("fixture income query failure")
		repo, _ := newDegradationSQL(t, degradationSQLStep{contains: `FROM "operation_ledger_entries"`, err: wantErr})
		got, err := NewOperations(repo.db).ChannelIncomeTotalsAt(context.Background(), time.Time{}, time.Time{})
		if got != nil || !errors.Is(err, wantErr) {
			t.Fatalf("failed income totals=%v err=%v", got, err)
		}
	})
	t.Run("scan error", func(t *testing.T) {
		repo, _ := newDegradationSQL(t, degradationSQLStep{
			contains: `FROM "operation_ledger_entries"`,
			columns:  []string{"channel_id", "amount"},
			rows:     [][]driver.Value{{int64(7), "invalid amount"}},
		})
		got, err := NewOperations(repo.db).ChannelIncomeTotalsAt(context.Background(), time.Time{}, time.Time{})
		if got != nil || err == nil {
			t.Fatalf("invalid income totals=%v err=%v", got, err)
		}
	})
	t.Run("canceled context", func(t *testing.T) {
		repo, _ := newDegradationSQL(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := NewOperations(repo.db).ChannelIncomeTotalsAt(ctx, time.Time{}, time.Time{})
		if got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled income totals=%v err=%v", got, err)
		}
	})
}

// Requires an explicitly supplied disposable PostgreSQL URL. The shared helper
// creates an isolated schema; no application database or upstream is used.
func TestChannelIncomeTotalsAtPostgres(t *testing.T) {
	db := groupSettingsAcceptanceDB(t)
	if err := db.AutoMigrate(&Channel{}, &RelayStation{}, &BalanceSnapshot{}, &OperationLedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	operations := NewOperations(db)
	start := time.Date(2026, time.December, 4, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	firstBalance, secondBalance := 35.5, 80.25
	first := Channel{ID: 7, Name: "income-first", Type: ChannelTypeNewAPI, SiteURL: "https://income-first.invalid", BalanceMode: BalanceModeManual, ManualBalance: 35.5, LastBalance: &firstBalance, LastBalanceAt: &start, RechargeMultiplier: 9}
	second := Channel{ID: 8, Name: "income-second", Type: ChannelTypeNewAPI, SiteURL: "https://income-second.invalid", BalanceMode: BalanceModeManual, ManualBalance: 80.25, LastBalance: &secondBalance, LastBalanceAt: &start, RechargeMultiplier: 0.25}
	for _, channel := range []*Channel{&first, &second} {
		if err := db.Create(channel).Error; err != nil {
			t.Fatal(err)
		}
	}
	// A station ID equal to a channel ID, and unrelated station-only income,
	// must never infer a channel association.
	station := RelayStation{ID: first.ID, Name: "income-other-site", BaseURL: "https://income-other.invalid"}
	if err := db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
	zeroID := uint(0)
	entries := []OperationLedgerEntry{
		{ChannelID: &first.ID, Direction: "income", Category: "refund", Amount: 10.25, OccurredAt: start},
		{ChannelID: &first.ID, Direction: "income", Category: "sales", Amount: 20.5, OccurredAt: end},
		{ChannelID: &first.ID, Direction: "income", Category: "custom_income", Amount: 3.75, OccurredAt: start.Add(time.Hour)},
		{ChannelID: &first.ID, Direction: "income", Category: "upstream_recharge", Amount: 2, OccurredAt: start.Add(time.Hour)},
		{ChannelID: &second.ID, RelayStationID: &station.ID, Direction: "income", Category: "other", Amount: 7.25, OccurredAt: start.Add(time.Hour)},
		{ChannelID: &first.ID, Direction: "income", Category: "sales", Amount: 1.5, OccurredAt: start.Add(-time.Microsecond)},
		{ChannelID: &first.ID, Direction: "income", Category: "sales", Amount: 100, OccurredAt: end.Add(time.Microsecond)},
		{ChannelID: &first.ID, Direction: "income", Category: "sales", Amount: 1000, OccurredAt: end.AddDate(10, 0, 0)},
		{Direction: "income", Category: "sales", Amount: 9000, OccurredAt: start},
		{RelayStationID: &station.ID, Direction: "income", Category: "sales", Amount: 9000, OccurredAt: start},
		{ChannelID: &zeroID, Direction: "income", Category: "sales", Amount: 9000, OccurredAt: start},
		{ChannelID: &first.ID, Direction: "expense", Category: "refund", Amount: 9000, OccurredAt: start},
		{ChannelID: &first.ID, Direction: "expense", Category: "operating_expense", Amount: 9000, OccurredAt: start},
		{ChannelID: &first.ID, Direction: "expense", Category: "upstream_recharge", Amount: 50, OccurredAt: start},
		{ChannelID: &first.ID, Direction: "income", Category: "sales", Amount: 9000, Currency: "USD", OccurredAt: start},
		{ChannelID: &first.ID, Direction: "income", Category: "sales", Amount: 9000, Currency: "EUR", OccurredAt: start},
	}
	if err := db.Create(&entries).Error; err != nil {
		t.Fatal(err)
	}
	if entries[0].Currency != "CNY" {
		t.Fatalf("default income currency=%q want=CNY", entries[0].Currency)
	}
	// Explicitly unknown currency is not CNY. Ordinary omitted input uses the
	// model default above, while legacy/invalid blank storage is excluded.
	if err := db.Exec("INSERT INTO operation_ledger_entries (direction,category,amount,currency,description,channel_id,occurred_at) VALUES (?,?,?,?,?,?,?)", "income", "sales", 9000, "", "unknown currency", first.ID, start).Error; err != nil {
		t.Fatal(err)
	}
	assertTotals := func(since, until time.Time, want map[uint]float64) {
		t.Helper()
		got, err := operations.ChannelIncomeTotalsAt(ctx, since, until)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("income totals [%v,%v]=%v err=%v want=%v", since, until, got, err, want)
		}
	}
	assertTotals(start, end, map[uint]float64{first.ID: 36.5, second.ID: 7.25})
	assertTotals(start, end.Add(-time.Nanosecond), map[uint]float64{first.ID: 16, second.ID: 7.25})
	assertTotals(end, end, map[uint]float64{first.ID: 20.5})
	assertTotals(time.Time{}, end, map[uint]float64{first.ID: 38, second.ID: 7.25})
	assertTotals(start, time.Time{}, map[uint]float64{first.ID: 1136.5, second.ID: 7.25})
	assertTotals(time.Time{}, time.Time{}, map[uint]float64{first.ID: 1138, second.ID: 7.25})
	assertTotals(end, start, map[uint]float64{})
	assertTotals(end.Add(time.Hour), end.Add(2*time.Hour), map[uint]float64{})

	rechargesBefore, err := operations.ChannelRechargeTotals()
	if err != nil || !reflect.DeepEqual(rechargesBefore, map[uint]float64{first.ID: 50}) {
		t.Fatalf("recharge fixture=%v err=%v", rechargesBefore, err)
	}
	var channelsBefore []Channel
	if err := db.Order("id").Find(&channelsBefore).Error; err != nil {
		t.Fatal(err)
	}
	entry := OperationLedgerEntry{ChannelID: &first.ID, Direction: "income", Category: "sales", Amount: 2.5, OccurredAt: start.Add(2 * time.Hour)}
	if err := operations.CreateLedger(&entry); err != nil {
		t.Fatal(err)
	}
	assertTotals(start, end, map[uint]float64{first.ID: 39, second.ID: 7.25})
	entry.Amount = 8.5
	if err := operations.UpdateLedger(&entry); err != nil {
		t.Fatal(err)
	}
	assertTotals(start, end, map[uint]float64{first.ID: 45, second.ID: 7.25})
	entry.ChannelID = &second.ID
	if err := operations.UpdateLedger(&entry); err != nil {
		t.Fatal(err)
	}
	assertTotals(start, end, map[uint]float64{first.ID: 36.5, second.ID: 15.75})
	entry.Direction = "expense"
	if err := operations.UpdateLedger(&entry); err != nil {
		t.Fatal(err)
	}
	assertTotals(start, end, map[uint]float64{first.ID: 36.5, second.ID: 7.25})
	entry.Direction = "income"
	if err := operations.UpdateLedger(&entry); err != nil {
		t.Fatal(err)
	}
	assertTotals(start, end, map[uint]float64{first.ID: 36.5, second.ID: 15.75})
	if err := operations.DeleteLedger(entry.ID); err != nil {
		t.Fatal(err)
	}
	assertTotals(start, end, map[uint]float64{first.ID: 36.5, second.ID: 7.25})

	rechargesAfter, err := operations.ChannelRechargeTotals()
	if err != nil || !reflect.DeepEqual(rechargesAfter, rechargesBefore) {
		t.Fatalf("income CRUD changed recharge totals=%v before=%v err=%v", rechargesAfter, rechargesBefore, err)
	}
	var channelsAfter []Channel
	if err := db.Order("id").Find(&channelsAfter).Error; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(channelsAfter, channelsBefore) {
		t.Fatalf("income reads/CRUD changed channel state: before=%+v after=%+v", channelsBefore, channelsAfter)
	}
	var balanceSnapshots int64
	if err := db.Model(&BalanceSnapshot{}).Count(&balanceSnapshots).Error; err != nil || balanceSnapshots != 0 {
		t.Fatalf("income created balance snapshots=%d err=%v", balanceSnapshots, err)
	}
}
