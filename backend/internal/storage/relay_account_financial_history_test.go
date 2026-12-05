package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"strings"
	"testing"
	"time"
)

func financialHistoryFixtureArchive(t *testing.T, timezone, startDate, endDate string, capturedAt time.Time) RelayAccountUsageArchive {
	t.Helper()
	start, end, err := accountUsageArchiveDates(timezone, startDate, endDate)
	if err != nil {
		t.Fatal(err)
	}
	key, err := AccountUsageArchiveQueryKey(timezone, startDate, endDate)
	if err != nil {
		t.Fatal(err)
	}
	until := capturedAt
	if end.Before(until) {
		until = end
	}
	return RelayAccountUsageArchive{RelayStationID: 1, SourceKey: strings.Repeat("a", 64), AccountExternalID: 11,
		QueryKey: key, Since: start, Until: until, QueryTimezone: timezone, QueryStartDate: startDate, QueryEndDate: endDate,
		CapturedAt: capturedAt, UserCharge: 10, BaseCost: 8, AccountCost: 4, CostsComplete: true, Evidence: "unbound"}
}

func TestAccountUsageArchiveQueryKey(t *testing.T) {
	key, err := AccountUsageArchiveQueryKey("UTC", "2026-01-02", "2026-01-03")
	digest := sha256.Sum256([]byte("UTC\n2026-01-02\n2026-01-03"))
	if err != nil || key != hex.EncodeToString(digest[:]) {
		t.Fatalf("canonical key=%q, %v", key, err)
	}
	other, err := AccountUsageArchiveQueryKey("Asia/Shanghai", "2026-01-02", "2026-01-03")
	if err != nil || other == key {
		t.Fatal("different timezone reused query identity")
	}
	for _, dates := range [][3]string{
		{"", "2026-01-01", "2026-01-01"}, {"Local", "2026-01-01", "2026-01-01"},
		{"UTC+8", "2026-01-01", "2026-01-01"}, {"UTC\nfixture", "2026-01-01", "2026-01-01"},
		{" UTC", "2026-01-01", "2026-01-01"}, {"Not/AZone", "2026-01-01", "2026-01-01"},
		{"UTC", "2026-02-29", "2026-03-01"}, {"UTC", "2026-01-2", "2026-01-03"},
		{"UTC", "2026-01-03", "2026-01-02"}, {"UTC", "0000-01-01", "2026-01-01"},
		{"UTC", "2026-01-01", "9999-12-31"}, {"UTC", "2026-01-01\n", "2026-01-02"},
	} {
		if _, err := AccountUsageArchiveQueryKey(dates[0], dates[1], dates[2]); err == nil {
			t.Errorf("invalid native query accepted: %q", dates)
		}
	}
}

func TestAccountUsageArchiveDateAndMoneyValidation(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	valid := financialHistoryFixtureArchive(t, "UTC", "2026-11-03", "2026-11-03", now.Add(-time.Minute))
	if _, err := prepareAccountUsageArchive(valid, now); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		change func(*RelayAccountUsageArchive)
	}{
		{"station", func(r *RelayAccountUsageArchive) { r.RelayStationID = 0 }},
		{"account", func(r *RelayAccountUsageArchive) { r.AccountExternalID = -1 }},
		{"source", func(r *RelayAccountUsageArchive) { r.SourceKey = "endpoint-is-not-a-hash" }},
		{"source-uppercase", func(r *RelayAccountUsageArchive) { r.SourceKey = strings.Repeat("A", 64) }},
		{"source-length", func(r *RelayAccountUsageArchive) { r.SourceKey += "a" }},
		{"key", func(r *RelayAccountUsageArchive) { r.QueryKey = strings.Repeat("b", 64) }},
		{"negative-charge", func(r *RelayAccountUsageArchive) { r.UserCharge = -1 }},
		{"nan-charge", func(r *RelayAccountUsageArchive) { r.UserCharge = math.NaN() }},
		{"inf-charge", func(r *RelayAccountUsageArchive) { r.UserCharge = math.Inf(1) }},
		{"negative-base", func(r *RelayAccountUsageArchive) { r.BaseCost = -1 }},
		{"nan-base", func(r *RelayAccountUsageArchive) { r.BaseCost = math.NaN() }},
		{"inf-base", func(r *RelayAccountUsageArchive) { r.BaseCost = math.Inf(-1) }},
		{"negative-cost", func(r *RelayAccountUsageArchive) { r.AccountCost = -1 }},
		{"nan-cost", func(r *RelayAccountUsageArchive) { r.AccountCost = math.NaN() }},
		{"inf-cost", func(r *RelayAccountUsageArchive) { r.AccountCost = math.Inf(1) }},
		{"negative-multiplier", func(r *RelayAccountUsageArchive) { n := -1.0; r.CostMultiplier = &n }},
		{"nan-multiplier", func(r *RelayAccountUsageArchive) { n := math.NaN(); r.CostMultiplier = &n }},
		{"zero-channel", func(r *RelayAccountUsageArchive) { n := uint(0); r.MonitorChannelID = &n }},
		{"zero-binding", func(r *RelayAccountUsageArchive) { n := uint(0); r.BindingID = &n }},
		{"group-size", func(r *RelayAccountUsageArchive) { r.UpstreamGroup = strings.Repeat("g", 257) }},
		{"group-control", func(r *RelayAccountUsageArchive) { r.UpstreamGroup = "group\nraw-response" }},
		{"group-invalid-utf8", func(r *RelayAccountUsageArchive) { r.UpstreamGroup = string([]byte{255}) }},
		{"evidence-size", func(r *RelayAccountUsageArchive) { r.Evidence = strings.Repeat("e", 129) }},
		{"evidence-raw", func(r *RelayAccountUsageArchive) { r.Evidence = "{\"raw\":\"response\"}" }},
		{"evidence-whitespace", func(r *RelayAccountUsageArchive) { r.Evidence = "raw log" }},
		{"since-zero", func(r *RelayAccountUsageArchive) { r.Since = time.Time{} }},
		{"since-nonmidnight", func(r *RelayAccountUsageArchive) { r.Since = r.Since.Add(time.Second) }},
		{"until-zero", func(r *RelayAccountUsageArchive) { r.Until = time.Time{} }},
		{"until-equal", func(r *RelayAccountUsageArchive) { r.Until = r.Since }},
		{"until-before", func(r *RelayAccountUsageArchive) { r.Until = r.Since.Add(-time.Second) }},
		{"until-after-query", func(r *RelayAccountUsageArchive) { r.Until = r.Since.Add(25 * time.Hour); r.CapturedAt = r.Until }},
		{"until-after-capture", func(r *RelayAccountUsageArchive) { r.Until = r.CapturedAt.Add(time.Second) }},
		{"capture-zero", func(r *RelayAccountUsageArchive) { r.CapturedAt = time.Time{} }},
		{"capture-future", func(r *RelayAccountUsageArchive) { r.CapturedAt = now.Add(time.Second) }},
		{"end-invalid", func(r *RelayAccountUsageArchive) { r.QueryEndDate = "2026-02-29" }},
		{"timezone-local", func(r *RelayAccountUsageArchive) { r.QueryTimezone = "Local" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := valid
			test.change(&row)
			if _, err := prepareAccountUsageArchive(row, now); err == nil {
				t.Fatal("invalid archive accepted")
			}
		})
	}
	boundary := valid
	boundary.UpstreamGroup, boundary.Evidence = strings.Repeat("g", 256), strings.Repeat("e", 128)
	zero := 0.0
	boundary.UserCharge, boundary.BaseCost, boundary.AccountCost, boundary.CostMultiplier = 0, 0, 0, &zero
	if _, err := prepareAccountUsageArchive(boundary, now); err != nil {
		t.Fatalf("zero amounts/exact metadata boundary rejected: %v", err)
	}

	// Date windows preserve native calendar DST, not a guessed 24-hour duration.
	for _, test := range []struct {
		date     string
		duration time.Duration
	}{{"2026-03-08", 23 * time.Hour}, {"2026-11-01", 25 * time.Hour}} {
		start, end, err := accountUsageArchiveDates("America/New_York", test.date, test.date)
		if err != nil || end.Sub(start) != test.duration {
			t.Fatalf("DST %s duration=%s, %v", test.date, end.Sub(start), err)
		}
		row := financialHistoryFixtureArchive(t, "America/New_York", test.date, test.date, end.Add(time.Minute))
		if _, err := prepareAccountUsageArchive(row, now); err != nil {
			t.Fatalf("DST archive rejected: %v", err)
		}
	}
	all := financialHistoryFixtureArchive(t, "Asia/Shanghai", "1970-01-01", "2026-11-03", now)
	if _, err := prepareAccountUsageArchive(all, now); err != nil {
		t.Fatalf("explicit all-time start rejected: %v", err)
	}
}

func TestAccountFinancialValidationBeforeDatabase(t *testing.T) {
	// Invalid inputs must be rejected before even opening a database transaction.
	repo := NewRelayStations(nil)
	ctx := context.Background()
	now := time.Now().UTC().Add(-time.Second)
	source := strings.Repeat("a", 64)
	value := RelayAccountFinancialBinding{AccountExternalID: 11, Evidence: "unbound"}
	for _, test := range []struct {
		name    string
		station uint
		source  string
		rows    []RelayAccountFinancialBinding
		live    []int64
		at      time.Time
	}{
		{"station", 0, source, []RelayAccountFinancialBinding{value}, []int64{11}, now},
		{"source", 1, "invalid", []RelayAccountFinancialBinding{value}, []int64{11}, now},
		{"time", 1, source, []RelayAccountFinancialBinding{value}, []int64{11}, time.Time{}},
		{"future", 1, source, []RelayAccountFinancialBinding{value}, []int64{11}, now.Add(time.Hour)},
		{"missing-resolved", 1, source, nil, []int64{11}, now},
		{"not-live", 1, source, []RelayAccountFinancialBinding{value}, []int64{12}, now},
		{"negative-ID", 1, source, []RelayAccountFinancialBinding{value}, []int64{-1}, now},
		{"duplicate-live", 1, source, []RelayAccountFinancialBinding{value, value}, []int64{11, 11}, now},
		{"too-many", 1, source, make([]RelayAccountFinancialBinding, MaxRelayAccountFinancialBatch+1), make([]int64, MaxRelayAccountFinancialBatch+1), now},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := repo.ObserveAccountFinancialBindings(ctx, test.station, test.source, test.rows, test.live, test.at); err == nil {
				t.Fatal("invalid observation accepted")
			}
		})
	}
	for _, change := range []func(*RelayAccountFinancialBinding){
		func(r *RelayAccountFinancialBinding) { r.RelayStationID = 2 },
		func(r *RelayAccountFinancialBinding) { r.SourceKey = strings.Repeat("b", 64) },
		func(r *RelayAccountFinancialBinding) { r.UpstreamGroup = strings.Repeat("g", 257) },
		func(r *RelayAccountFinancialBinding) { r.Evidence = "raw\nresponse" },
		func(r *RelayAccountFinancialBinding) { n := math.Inf(1); r.CostMultiplier = &n },
	} {
		row := value
		change(&row)
		if err := repo.ObserveAccountFinancialBindings(ctx, 1, source, []RelayAccountFinancialBinding{row}, []int64{11}, now); err == nil {
			t.Fatal("invalid binding accepted")
		}
	}
	if err := repo.SaveAccountUsageArchives(ctx, make([]RelayAccountUsageArchive, MaxRelayAccountFinancialBatch+1)); err == nil {
		t.Fatal("oversized archive batch accepted")
	}
	for _, limit := range []int{-1, 0, 201} {
		if _, err := repo.ListAccountUsageArchives(ctx, 1, source, 11, limit); err == nil {
			t.Fatal("unbounded archive limit accepted")
		}
	}
	if _, err := repo.ListAccountFinancialBindings(ctx, []uint{0}); err == nil {
		t.Fatal("invalid station list accepted")
	}
	if _, err := repo.ListAccountFinancialBindings(ctx, make([]uint, MaxRelayAccountFinancialBatch+1)); err == nil {
		t.Fatal("oversized station list accepted")
	}
	if err := repo.MarkAccountFinancialDeleted(ctx, 1, source, 0, now); err == nil {
		t.Fatal("invalid delete ID accepted")
	}
	for _, test := range []struct {
		station uint
		source  string
	}{{0, source}, {1, ""}, {1, strings.Repeat("A", 64)}, {1, source + "a"}, {1, "https://fixture.invalid"}} {
		if err := repo.SetAccountFinancialSourceKey(ctx, test.station, test.source); err == nil {
			t.Fatal("invalid source marker accepted")
		}
	}
	if err := repo.SaveAccountUsageArchives(ctx, nil); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := repo.SaveAccountUsageArchives(cancelled, nil); err != context.Canceled {
		t.Fatalf("cancelled empty write error=%v", err)
	}
}

func TestAccountUsageArchiveDedupCadence(t *testing.T) {
	at := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	original := financialHistoryFixtureArchive(t, "UTC", "2026-11-03", "2026-11-03", at)
	unchanged := original
	unchanged.CapturedAt, unchanged.Until = at.Add(3*time.Hour), at.Add(3*time.Hour)
	if keepAccountUsageArchive(unchanged, original) {
		t.Fatal("moving end/capture manufactured unchanged rows")
	}
	changed := original
	changed.UserCharge++
	changed.CapturedAt, changed.Until = at.Add(59*time.Minute), at.Add(59*time.Minute)
	if keepAccountUsageArchive(changed, original) {
		t.Fatal("changing open-date amounts sampled more than hourly")
	}
	changed.CapturedAt, changed.Until = at.Add(time.Hour), at.Add(time.Hour)
	if !keepAccountUsageArchive(changed, original) {
		t.Fatal("hourly changed amount was not sampled")
	}
	changed.CapturedAt, changed.Until = at.Add(time.Minute), at.Add(time.Minute)
	changed.UserChargeExcluded = true
	if !keepAccountUsageArchive(changed, original) {
		t.Fatal("new attribution was throttled")
	}
	changed.CapturedAt = at
	if keepAccountUsageArchive(changed, original) {
		t.Fatal("equal capture mutated original evidence")
	}
	closed := financialHistoryFixtureArchive(t, "UTC", "2026-11-02", "2026-11-02", at)
	closedChanged := closed
	closedChanged.CapturedAt, closedChanged.AccountCost = at.Add(time.Second), closed.AccountCost+1
	if !keepAccountUsageArchive(closedChanged, closed) {
		t.Fatal("late closed-date final amount was throttled")
	}
	closedChanged.AccountCost = closed.AccountCost
	if keepAccountUsageArchive(closedChanged, closed) {
		t.Fatal("closed identical amount did not deduplicate")
	}
}
