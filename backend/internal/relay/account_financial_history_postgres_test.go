package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// These tests require an explicitly supplied disposable, loopback PostgreSQL.
// Every migration, trigger and fixture row belongs to a fresh schema. Neither
// the application database configuration nor a real Sub2API URL is consulted.
func financialHistoryPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("GATEWAYOPS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set GATEWAYOPS_TEST_DATABASE_URL to a disposable loopback PostgreSQL test database")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") ||
		(parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost" && parsed.Hostname() != "::1") ||
		!strings.Contains(strings.Trim(parsed.Path, "/"), "test") {
		t.Fatal("financial history integration tests require an explicit loopback PostgreSQL test database URL")
	}
	base, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	baseSQL, err := base.DB()
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("relay_financial_history_test_%d", time.Now().UnixNano())
	validSchema := regexp.MustCompile(`^relay_financial_history_test_[0-9]+$`)
	if !validSchema.MatchString(schema) {
		t.Fatal("invalid generated integration schema")
	}
	if err := base.Exec(`CREATE SCHEMA "` + schema + `"`).Error; err != nil {
		_ = baseSQL.Close()
		t.Fatal(err)
	}
	// Register this first so the schema-scoped connection is closed before DROP.
	t.Cleanup(func() {
		defer baseSQL.Close()
		if !validSchema.MatchString(schema) {
			t.Error("refusing to clean an unexpected schema")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := base.WithContext(ctx).Exec(`DROP SCHEMA "` + schema + `" CASCADE`).Error; err != nil {
			t.Errorf("clean exactly the financial integration schema: %v", err)
		}
	})
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := gorm.Open(postgres.Open(parsed.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(6)
	t.Cleanup(func() { _ = sqlDB.Close() })
	var currentSchema string
	if err := db.Raw("SELECT current_schema()").Scan(&currentSchema).Error; err != nil || currentSchema != schema {
		t.Fatalf("migration connection escaped its isolated schema: schema=%q err=%v", currentSchema, err)
	}
	if err := storage.AutoMigrate(db); err != nil {
		t.Fatalf("migrate isolated financial schema: %v", err)
	}
	return db
}

type financialHistoryPGSeed struct {
	id       int64
	name     string
	excluded bool
}

type financialHistoryPGMoney struct{ charge, base, account float64 }

type financialHistoryPGSource struct {
	accounts    map[int64]map[string]any
	money       map[int64]financialHistoryPGMoney
	groupStatus int
	deleteFail  map[int64]bool
	legacyStats bool
	total       *float64
	apiKey      string
}

type financialHistoryPGRequest struct{ method, path, account string }

type financialHistoryPGUpstream struct {
	t        *testing.T
	mu       sync.Mutex
	sources  map[string]*financialHistoryPGSource
	requests []financialHistoryPGRequest
}

func (upstream *financialHistoryPGUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	upstream.requests = append(upstream.requests, financialHistoryPGRequest{r.Method, r.URL.Path, r.URL.Query().Get("account_id")})
	prefix, path := "", r.URL.Path
	if strings.HasPrefix(path, "/replacement/") {
		prefix, path = "/replacement", strings.TrimPrefix(path, "/replacement")
	}
	source := upstream.sources[prefix]
	if source == nil {
		upstream.t.Errorf("unconfigured local financial source %q", prefix)
		http.Error(w, "unexpected source", http.StatusBadRequest)
		return
	}
	apiKey := source.apiKey
	if apiKey == "" {
		apiKey = "financial-fixture-key"
	}
	if r.Header.Get("x-api-key") != apiKey {
		upstream.t.Error("fixture received an unexpected admin credential")
		http.Error(w, "fixture credential required", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	respond := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data}) }
	switch {
	case r.Method == http.MethodGet && path == "/api/v1/admin/groups/all":
		if source.groupStatus != 0 {
			http.Error(w, "fixture group inventory unavailable", source.groupStatus)
			return
		}
		respond([]any{})
	case r.Method == http.MethodGet && (path == "/api/v1/admin/channels" || path == "/api/v1/admin/users"):
		respond(map[string]any{"items": []any{}, "pages": 1, "total": 0})
	case r.Method == http.MethodGet && path == "/api/v1/admin/accounts":
		ids := make([]int64, 0, len(source.accounts))
		for id := range source.accounts {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		items := make([]any, 0, len(ids))
		for _, id := range ids {
			items = append(items, source.accounts[id])
		}
		respond(map[string]any{"items": items, "pages": 1, "total": len(items)})
	case r.Method == http.MethodGet && path == "/api/v1/admin/usage/stats":
		query := r.URL.Query()
		if query.Get("timezone") != "UTC" || (!source.legacyStats && query.Get("nocache") != "true") || query.Get("start_time") != "" || query.Get("end_time") != "" {
			upstream.t.Errorf("financial collection changed the native date-query contract: %v", query)
		}
		for _, field := range []string{"start_date", "end_date"} {
			if _, err := time.Parse(time.DateOnly, query.Get(field)); err != nil {
				upstream.t.Errorf("invalid native financial date %s=%q", field, query.Get(field))
			}
		}
		if query.Get("account_id") == "" {
			total := 50.0
			if source.total != nil {
				total = *source.total
			}
			respond(map[string]any{"total_actual_cost": total})
			return
		}
		id, err := strconv.ParseInt(query.Get("account_id"), 10, 64)
		money, ok := source.money[id]
		if err != nil || !ok {
			upstream.t.Errorf("unexpected financial account query %q", query.Get("account_id"))
			http.Error(w, "unexpected account stats", http.StatusBadRequest)
			return
		}
		// Stats remain queryable by ID after that ID leaves live inventory.
		respond(map[string]any{"total_actual_cost": money.charge, "total_cost": money.base, "total_account_cost": money.account})
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/api/v1/admin/accounts/"):
		id, err := strconv.ParseInt(strings.TrimPrefix(path, "/api/v1/admin/accounts/"), 10, 64)
		if err != nil || source.accounts[id] == nil {
			upstream.t.Errorf("unexpected or repeated fixture account DELETE: %s", path)
			http.Error(w, "unexpected delete", http.StatusBadRequest)
			return
		}
		if source.deleteFail[id] {
			http.Error(w, "fixture refused second account delete", http.StatusBadRequest)
			return
		}
		delete(source.accounts, id)
		respond(map[string]any{})
	default:
		upstream.t.Errorf("unmocked financial operation: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected operation", http.StatusBadRequest)
	}
}

// The transport enforces the boundary before dialing. Only the fixture's exact
// loopback authority and inventory/stats/explicit DELETE routes may be reached;
// probes, PUTs, redirects and all other origins are denied even on test failure.
type financialHistoryPGTransport struct {
	t    *testing.T
	host string
	base http.RoundTripper
}

func (transport financialHistoryPGTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	allowed := request.URL.Scheme == "http" && request.URL.Host == transport.host && request.URL.User == nil
	path := strings.TrimPrefix(request.URL.Path, "/replacement")
	if request.Method == http.MethodGet {
		switch path {
		case "/api/v1/admin/groups/all", "/api/v1/admin/channels", "/api/v1/admin/accounts", "/api/v1/admin/users", "/api/v1/admin/usage/stats":
		default:
			allowed = false
		}
	} else if request.Method == http.MethodDelete && !strings.HasPrefix(request.URL.Path, "/replacement") {
		allowed = allowed && (path == "/api/v1/admin/accounts/11" || path == "/api/v1/admin/accounts/12")
	} else {
		allowed = false
	}
	if !allowed {
		transport.t.Errorf("blocked unmocked financial request: %s %s", request.Method, request.URL.Redacted())
		return nil, errors.New("financial fixture blocked an unmocked or paid request")
	}
	return transport.base.RoundTrip(request)
}

type financialHistoryPGFixture struct {
	t         *testing.T
	db        *gorm.DB
	repo      *storage.RelayStations
	cipher    *crypto.Cipher
	server    *httptest.Server
	upstream  *financialHistoryPGUpstream
	station   storage.RelayStation
	channel   storage.Channel
	rate      storage.RateSnapshot
	since     time.Time
	until     time.Time
	protected financialHistoryPGProtected
}

type financialHistoryPGProtected struct {
	ManualBalance, RechargeMultiplier float64
	Baseline, LastBalance             *float64
	LastBalanceAt                     *time.Time
	Snapshots                         []storage.BalanceSnapshot
	Recharges                         []storage.BalanceChangeLog
	Ledger                            []storage.OperationLedgerEntry
}

func newFinancialHistoryPGFixture(t *testing.T, seeds ...financialHistoryPGSeed) *financialHistoryPGFixture {
	t.Helper()
	db := financialHistoryPostgresDB(t)
	cipher, err := crypto.NewCipher("financial-history-isolated-integration")
	if err != nil {
		t.Fatal(err)
	}
	key, err := cipher.Encrypt("financial-fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	upstream := &financialHistoryPGUpstream{t: t, sources: map[string]*financialHistoryPGSource{}}
	source := &financialHistoryPGSource{accounts: map[int64]map[string]any{}, money: map[int64]financialHistoryPGMoney{}, deleteFail: map[int64]bool{}}
	upstream.sources[""] = source
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	now := time.Now().UTC().Truncate(time.Microsecond).Add(-2 * time.Second)
	baseline, balance := 12.34, 345.67
	f := &financialHistoryPGFixture{t: t, db: db, repo: storage.NewRelayStations(db), cipher: cipher, server: server, upstream: upstream,
		station: storage.RelayStation{Name: "isolated-financial-station", BaseURL: server.URL, APIKeyCipher: key},
		channel: storage.Channel{Name: "historical-financial-owner", Type: storage.ChannelTypeSub2API, SiteURL: "https://historical-upstream.example.test", Username: "fixture", PasswordCipher: "unused", BalanceMode: storage.BalanceModeManual, ManualBalance: 123.456, RechargeMultiplier: 1.5, ManualUsageBaseline: &baseline, LastBalance: &balance, LastBalanceAt: &now, MonitorEnabled: true},
		since:   time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -2), until: now}
	if err := db.Create(&f.station).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&f.channel).Error; err != nil {
		t.Fatal(err)
	}
	f.rate = storage.RateSnapshot{ChannelID: f.channel.ID, ModelName: "frozen-group", Ratio: .25, Source: storage.RateSnapshotSourceManual, FirstSeenAt: now, LastSeenAt: now}
	if err := db.Create(&f.rate).Error; err != nil {
		t.Fatal(err)
	}
	for _, seed := range seeds {
		cost := .42
		account := storage.RelayAccount{RelayStationID: f.station.ID, ExternalID: seed.id, Name: seed.name, BaseURL: f.channel.SiteURL, Type: "oauth", Platform: "openai", Status: "active", Schedulable: true, RateMultiplier: &cost, RateSource: "upstream_probe", RateObservedAt: &now, UserChargeExcluded: seed.excluded, SyncedAt: now}
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
		override := storage.RelayAccountCostOverride{RelayStationID: f.station.ID, RelayAccountExternalID: seed.id, Mode: "channel_group", MonitorChannelID: &f.channel.ID, UpstreamGroup: f.rate.ModelName}
		if err := db.Create(&override).Error; err != nil {
			t.Fatal(err)
		}
		source.accounts[seed.id] = map[string]any{"id": seed.id, "name": seed.name, "platform": "openai", "type": "oauth", "status": "active", "schedulable": true, "credentials": map[string]any{"base_url": f.channel.SiteURL}}
		switch seed.id {
		case 11:
			source.money[seed.id] = financialHistoryPGMoney{10, 20, 999}
		case 12:
			source.money[seed.id] = financialHistoryPGMoney{7, 8, 888}
		default:
			t.Fatal("fixture only permits explicitly mocked account IDs 11 and 12")
		}
	}
	snapshot := storage.BalanceSnapshot{ChannelID: f.channel.ID, Balance: balance, SampledAt: now}
	if err := db.Create(&snapshot).Error; err != nil {
		t.Fatal(err)
	}
	recharge := storage.BalanceChangeLog{ChannelID: f.channel.ID, BalanceSnapshotID: snapshot.ID, PreviousBalance: balance - 25, NewBalance: balance, Delta: 25, Kind: "recharge", DetectedAt: now}
	if err := db.Create(&recharge).Error; err != nil {
		t.Fatal(err)
	}
	ledger := storage.OperationLedgerEntry{Direction: "income", Category: "recharge", Amount: 17.5, Currency: "CNY", Description: "isolated financial preservation sentinel", Source: "manual", ChannelID: &f.channel.ID, RelayStationID: &f.station.ID, OccurredAt: now}
	if err := db.Create(&ledger).Error; err != nil {
		t.Fatal(err)
	}
	f.protected = f.protectedState()
	t.Cleanup(func() {
		if got := f.protectedState(); !reflect.DeepEqual(got, f.protected) {
			t.Errorf("financial history workflow changed balance/recharge/ledger: got=%+v want=%+v", got, f.protected)
		}
	})
	return f
}

func (f *financialHistoryPGFixture) service() *Service {
	f.t.Helper()
	svc := NewService(f.repo, f.cipher, storage.NewChannels(f.db), storage.NewRates(f.db))
	parsed, err := url.Parse(f.server.URL)
	if err != nil {
		f.t.Fatal(err)
	}
	svc.client = &http.Client{Timeout: 5 * time.Second, Transport: financialHistoryPGTransport{f.t, parsed.Host, f.server.Client().Transport}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("financial fixture forbids redirects") }}
	svc.EnableAccountFinancialHistory()
	if err := svc.ObserveAccountFinancialHistory(context.Background()); err != nil {
		f.t.Fatalf("bootstrap financial history from local PostgreSQL: %v", err)
	}
	f.t.Cleanup(svc.StopMonitorBackgroundWork)
	return svc
}

func (f *financialHistoryPGFixture) protectedState() financialHistoryPGProtected {
	f.t.Helper()
	var channel storage.Channel
	if err := f.db.First(&channel, f.channel.ID).Error; err != nil {
		f.t.Fatal(err)
	}
	result := financialHistoryPGProtected{ManualBalance: channel.ManualBalance, RechargeMultiplier: channel.RechargeMultiplier, Baseline: channel.ManualUsageBaseline, LastBalance: channel.LastBalance, LastBalanceAt: channel.LastBalanceAt}
	for _, destination := range []any{&result.Snapshots, &result.Recharges, &result.Ledger} {
		if err := f.db.Order("id").Find(destination).Error; err != nil {
			f.t.Fatal(err)
		}
	}
	return result
}

func (f *financialHistoryPGFixture) collect(svc *Service) ChannelStatisticsUsage {
	f.t.Helper()
	inputs, err := svc.PrepareChannelStatistics(context.Background(), []storage.Channel{f.channel})
	if err != nil {
		f.t.Fatalf("prepare financial history from PostgreSQL: %v", err)
	}
	result, err := svc.CollectChannelStatistics(context.Background(), inputs, f.since, f.until)
	if err != nil {
		f.t.Fatalf("collect financial history using only local mock HTTP: %v", err)
	}
	return result
}

func (f *financialHistoryPGFixture) assertUsage(got ChannelStatisticsUsage, cost, charge, excluded float64, count int) {
	f.t.Helper()
	total := got.Channels[f.channel.ID]
	if !total.Complete || total.Cost != cost || total.UserCharge != charge || total.MatchedAccountCount != count || got.TotalUserCharge != 50 || got.ExcludedUserCharge != excluded {
		f.t.Fatalf("historical attribution/exclusion mismatch: got=%+v total=%+v want cost=%v charge=%v excluded=%v matched=%d", got, total, cost, charge, excluded, count)
	}
}

func (f *financialHistoryPGFixture) bindings() []storage.RelayAccountFinancialBinding {
	f.t.Helper()
	var rows []storage.RelayAccountFinancialBinding
	if err := f.db.Order("id").Find(&rows).Error; err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *financialHistoryPGFixture) archives() []storage.RelayAccountUsageArchive {
	f.t.Helper()
	var rows []storage.RelayAccountUsageArchive
	if err := f.db.Order("id").Find(&rows).Error; err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *financialHistoryPGFixture) assertOriginalArchives(original []storage.RelayAccountUsageArchive) {
	f.t.Helper()
	for _, want := range original {
		var got storage.RelayAccountUsageArchive
		if err := f.db.First(&got, want.ID).Error; err != nil || !reflect.DeepEqual(got, want) {
			f.t.Fatalf("original archive attribution/raw amounts/query bounds/capture time changed: got=%+v want=%+v err=%v", got, want, err)
		}
	}
}

func (f *financialHistoryPGFixture) mirror() []storage.RelayAccount {
	f.t.Helper()
	rows, err := f.repo.ListAccounts(f.station.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *financialHistoryPGFixture) requests() []financialHistoryPGRequest {
	f.upstream.mu.Lock()
	defer f.upstream.mu.Unlock()
	return append([]financialHistoryPGRequest(nil), f.upstream.requests...)
}

func (f *financialHistoryPGFixture) assertTombstone(id int64, excluded bool) {
	f.t.Helper()
	var found *storage.RelayAccountFinancialBinding
	for _, row := range f.bindings() {
		if row.SourceKey == accountFinancialSourceKey(f.station.BaseURL) && row.AccountExternalID == id && row.ValidUntil == nil {
			copy := row
			found = &copy
		}
	}
	if found == nil || found.DeletedAt == nil || found.MonitorChannelID == nil || *found.MonitorChannelID != f.channel.ID || found.CostMultiplier == nil || *found.CostMultiplier != .25 || found.UserChargeExcluded != excluded || found.UpstreamGroup != "frozen-group" {
		f.t.Fatalf("deleted account lost durable financial attribution: %+v", found)
	}
}

func (f *financialHistoryPGFixture) changeCurrentRate() {
	f.t.Helper()
	if err := f.db.Model(&storage.RateSnapshot{}).Where("id = ?", f.rate.ID).Update("ratio", .9).Error; err != nil {
		f.t.Fatal(err)
	}
}

func TestAccountFinancialHistoryPostgresDeleteAndRestart(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", false}, financialHistoryPGSeed{12, "second", true})
	svc := f.service()
	before := f.collect(svc)
	f.assertUsage(before, 7, 10, 7, 2)
	original := f.archives()
	if len(original) != 2 {
		t.Fatalf("expected one original raw usage archive per account, got %d", len(original))
	}
	for _, row := range original {
		money := f.upstream.sources[""].money[row.AccountExternalID]
		if row.BindingID == nil || row.SourceKey != accountFinancialSourceKey(f.station.BaseURL) || row.MonitorChannelID == nil || *row.MonitorChannelID != f.channel.ID || row.CostMultiplier == nil || *row.CostMultiplier != .25 || row.BaseCost != money.base || row.AccountCost != money.account || row.UserCharge != money.charge || !row.CostsComplete || !row.Since.Equal(f.since) || !row.Until.Equal(f.until) || row.CapturedAt.Before(f.until) || row.QueryTimezone != "UTC" || row.QueryStartDate != f.since.Format(time.DateOnly) || row.QueryEndDate != f.until.Format(time.DateOnly) || row.UserChargeExcluded != (row.AccountExternalID == 12) {
			t.Fatalf("archive did not preserve original raw money, bounds and attribution: %+v", row)
		}
	}
	for _, id := range []int64{11, 12} {
		if err := svc.DeleteAccount(context.Background(), f.station.ID, id); err != nil {
			t.Fatalf("delete fixture account %d: %v", id, err)
		}
	}
	if rows := f.mirror(); len(rows) != 0 {
		t.Fatalf("successful empty remote inventory did not remove disposable account rows: %+v", rows)
	}
	overrides, err := f.repo.ListCostOverrides(f.station.ID)
	if err != nil || len(overrides) != 2 {
		t.Fatalf("account deletion removed durable-mode cost overrides: %+v err=%v", overrides, err)
	}
	f.assertTombstone(11, false)
	f.assertTombstone(12, true)
	f.changeCurrentRate()
	svc.StopMonitorBackgroundWork()
	restarted := f.service()
	after := f.collect(restarted)
	f.assertUsage(after, 7, 10, 7, 2)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("new Service repriced/reassigned deleted accounts: before=%+v after=%+v", before, after)
	}
	for _, want := range original {
		rows, err := restarted.AccountUsageArchives(context.Background(), f.station.ID, want.AccountExternalID, 200)
		// Identical fresh amounts are intentionally deduplicated. A new
		// Service must return the original evidence with its original time.
		if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], want) {
			t.Fatalf("new Service lost or rewrote the original account archive: account=%d rows=%+v want=%+v err=%v", want.AccountExternalID, rows, want, err)
		}
	}
	f.assertOriginalArchives(original)
}

func TestAccountFinancialHistoryPostgresRemoteDeletionSync(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", true})
	svc := f.service()
	f.assertUsage(f.collect(svc), 5, 0, 10, 1)
	original := f.archives()
	f.upstream.mu.Lock()
	delete(f.upstream.sources[""].accounts, 11)
	f.upstream.mu.Unlock()
	if err := svc.SyncSnapshot(context.Background(), f.station.ID); err != nil {
		t.Fatalf("sync complete inventory after direct upstream deletion: %v", err)
	}
	if rows := f.mirror(); len(rows) != 0 {
		t.Fatalf("direct upstream deletion remained in live mirror: %+v", rows)
	}
	f.assertTombstone(11, true)
	f.changeCurrentRate()
	f.assertUsage(f.collect(f.service()), 5, 0, 10, 1)
	f.assertOriginalArchives(original)
	for _, request := range f.requests() {
		if request.method != http.MethodGet {
			t.Fatalf("SyncSnapshot started a mutation/probe: %+v", request)
		}
	}
}

func TestAccountFinancialHistoryPostgresObservationFailureBlocksDelete(t *testing.T) {
	for _, all := range []bool{false, true} {
		t.Run(fmt.Sprintf("all=%v", all), func(t *testing.T) {
			f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", false})
			svc := f.service()
			before := f.bindings()
			// Inject a real PostgreSQL save failure, not an HTTP failure. The
			// function and trigger are scoped to this test's disposable schema.
			if err := f.db.Exec(`CREATE FUNCTION reject_fixture_financial_observation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture financial observation save failed'; END $$`).Error; err != nil {
				t.Fatal(err)
			}
			if err := f.db.Exec(`CREATE TRIGGER reject_fixture_financial_observation BEFORE INSERT OR UPDATE ON relay_account_financial_observations FOR EACH ROW EXECUTE FUNCTION reject_fixture_financial_observation()`).Error; err != nil {
				t.Fatal(err)
			}
			var err error
			if all {
				var deleted int
				deleted, err = svc.DeleteAllAccounts(context.Background(), f.station.ID)
				if deleted != 0 {
					t.Fatalf("observation failure reported remotely deleted accounts: %d", deleted)
				}
			} else {
				err = svc.DeleteAccount(context.Background(), f.station.ID, 11)
			}
			if err == nil || !strings.Contains(err.Error(), "未执行删除") {
				t.Fatalf("PostgreSQL observation failure did not stop remote deletion: %v", err)
			}
			if requests := f.requests(); len(requests) != 0 {
				t.Fatalf("failed local financial save reached upstream: %+v", requests)
			}
			if got := f.bindings(); !reflect.DeepEqual(got, before) || len(f.mirror()) != 1 {
				t.Fatalf("failed observation changed bindings or live mirror: got=%+v before=%+v", got, before)
			}
		})
	}
}

func TestAccountFinancialHistoryPostgresDeleteRefreshFailureTombstone(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", true})
	svc := f.service()
	f.assertUsage(f.collect(svc), 5, 0, 10, 1)
	original := f.archives()
	f.upstream.mu.Lock()
	f.upstream.sources[""].groupStatus = http.StatusBadRequest
	f.upstream.mu.Unlock()
	if err := svc.DeleteAccount(context.Background(), f.station.ID, 11); err == nil || !strings.Contains(err.Error(), "刷新本地快照失败") {
		t.Fatalf("expected DELETE success followed by group inventory failure, got %v", err)
	}
	if rows := f.mirror(); len(rows) != 1 || rows[0].ExternalID != 11 {
		t.Fatalf("fixture did not preserve the stale mirror after refresh failure: %+v", rows)
	}
	f.assertTombstone(11, true)
	// A stale live row and changed rate must not resurrect/reprice the ID that
	// was confirmed deleted before its subsequent snapshot request failed.
	if err := f.db.Model(&storage.RelayAccount{}).Where("relay_station_id = ? AND external_id = ?", f.station.ID, 11).Update("user_charge_excluded", false).Error; err != nil {
		t.Fatal(err)
	}
	f.changeCurrentRate()
	f.assertUsage(f.collect(f.service()), 5, 0, 10, 1)
	f.assertTombstone(11, true)
	f.assertOriginalArchives(original)
}

func TestAccountFinancialHistoryPostgresDeleteAllPartial(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", true}, financialHistoryPGSeed{12, "second", false})
	svc := f.service()
	f.assertUsage(f.collect(svc), 7, 7, 10, 2)
	original := f.archives()
	f.upstream.mu.Lock()
	f.upstream.sources[""].deleteFail[12] = true
	f.upstream.mu.Unlock()
	deleted, err := svc.DeleteAllAccounts(context.Background(), f.station.ID)
	if deleted != 1 || err == nil {
		t.Fatalf("second remote failure lost the first successful deletion: deleted=%d err=%v", deleted, err)
	}
	if rows := f.mirror(); len(rows) != 2 {
		t.Fatalf("partial delete unexpectedly replaced the live mirror: %+v", rows)
	}
	f.assertTombstone(11, true)
	for _, binding := range f.bindings() {
		if binding.AccountExternalID == 12 && binding.DeletedAt != nil {
			t.Fatalf("failed second DELETE was marked deleted: %+v", binding)
		}
	}
	if err := f.db.Model(&storage.RelayAccount{}).Where("relay_station_id = ? AND external_id = ?", f.station.ID, 11).Update("user_charge_excluded", false).Error; err != nil {
		t.Fatal(err)
	}
	f.assertUsage(f.collect(f.service()), 7, 7, 10, 2)
	var deletes []string
	for _, request := range f.requests() {
		if request.method == http.MethodDelete {
			deletes = append(deletes, request.path)
		}
	}
	if !reflect.DeepEqual(deletes, []string{"/api/v1/admin/accounts/11", "/api/v1/admin/accounts/12"}) {
		t.Fatalf("partial deletion was reordered/retried: %v", deletes)
	}
	f.assertOriginalArchives(original)
}

func TestAccountFinancialHistoryPostgresSourceChangeIsolation(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", true})
	svc := f.service()
	f.assertUsage(f.collect(svc), 5, 0, 10, 1)
	original := f.archives()
	oldSource := accountFinancialSourceKey(f.station.BaseURL)
	newURL := f.server.URL + "/replacement"
	newSource := accountFinancialSourceKey(newURL)
	f.upstream.mu.Lock()
	f.upstream.sources["/replacement"] = &financialHistoryPGSource{accounts: map[int64]map[string]any{11: {"id": 11, "name": "replacement-same-id", "platform": "openai", "type": "oauth", "status": "active", "schedulable": true, "credentials": map[string]any{"base_url": "https://unrelated-upstream.example.test"}, "extra": map[string]any{"upstream_billing_probe": map[string]any{"status": "ok", "data": map[string]any{"resolved_rate_multiplier": .6, "observed_at": f.until.Format(time.RFC3339Nano)}}}}}, money: map[int64]financialHistoryPGMoney{11: {2, 3, 4}}, deleteFail: map[int64]bool{}, groupStatus: http.StatusBadRequest}
	f.upstream.mu.Unlock()
	if _, err := svc.Update(f.station.ID, UpdateInput{BaseURL: &newURL}); err != nil {
		t.Fatalf("change fixture financial source: %v", err)
	}
	assertPending := func() {
		t.Helper()
		requestsBefore := len(f.requests())
		if _, err := svc.PrepareChannelStatistics(context.Background(), []storage.Channel{f.channel}); !errors.Is(err, errChannelStatisticsPrepare) {
			t.Fatalf("old mirror was accepted as the replacement source before successful sync: %v", err)
		}
		if err := svc.ObserveAccountFinancialHistory(context.Background()); err != nil {
			t.Fatalf("bootstrap should skip source awaiting sync: %v", err)
		}
		if len(f.requests()) != requestsBefore {
			t.Fatal("pending source preparation/observation reached upstream")
		}
		for _, binding := range f.bindings() {
			if binding.SourceKey == newSource {
				t.Fatalf("old account mirror was relabeled onto replacement source: %+v", binding)
			}
		}
		rows, err := svc.AccountUsageArchives(context.Background(), f.station.ID, 11, 200)
		if err != nil || len(rows) != 0 {
			t.Fatalf("current-source archive API leaked old-source evidence: %+v err=%v", rows, err)
		}
		station, err := f.repo.FindByID(f.station.ID)
		if err != nil || station.FinancialSourceKey != oldSource {
			t.Fatalf("source marker advanced before complete replacement snapshot: %+v err=%v", station, err)
		}
	}
	assertPending()
	if err := svc.SyncSnapshot(context.Background(), f.station.ID); err == nil {
		t.Fatal("expected replacement inventory failure")
	}
	assertPending()
	if rows := f.mirror(); len(rows) != 1 || !rows[0].UserChargeExcluded || rows[0].BaseURL != f.channel.SiteURL {
		t.Fatalf("failed replacement sync partially changed old mirror: %+v", rows)
	}
	f.upstream.mu.Lock()
	f.upstream.sources["/replacement"].groupStatus = 0
	f.upstream.mu.Unlock()
	if err := svc.SyncSnapshot(context.Background(), f.station.ID); err != nil {
		t.Fatalf("complete replacement source sync: %v", err)
	}
	station, err := f.repo.FindByID(f.station.ID)
	if err != nil || station.FinancialSourceKey != newSource {
		t.Fatalf("source marker did not publish with successful mirror: %+v err=%v", station, err)
	}
	rows := f.mirror()
	if len(rows) != 1 || rows[0].ExternalID != 11 || rows[0].UserChargeExcluded || rows[0].BaseURL != "https://unrelated-upstream.example.test" || rows[0].RateMultiplier == nil || *rows[0].RateMultiplier != .6 {
		t.Fatalf("new source reused old same-ID exclusion/account data: %+v", rows)
	}
	overrides, err := f.repo.ListCostOverrides(f.station.ID)
	if err != nil || len(overrides) != 0 {
		t.Fatalf("new source inherited old same-ID cost override: %+v err=%v", overrides, err)
	}
	var freshBinding *storage.RelayAccountFinancialBinding
	for _, binding := range f.bindings() {
		if binding.SourceKey == newSource && binding.AccountExternalID == 11 && binding.ValidUntil == nil {
			copy := binding
			freshBinding = &copy
		}
	}
	if freshBinding == nil || freshBinding.MonitorChannelID != nil || freshBinding.UserChargeExcluded || freshBinding.CostMultiplier != nil {
		t.Fatalf("new same-ID financial identity inherited old attribution: %+v", freshBinding)
	}
	restarted := f.service()
	beforeCollect := len(f.requests())
	f.assertUsage(f.collect(restarted), 0, 0, 0, 0)
	newRequests := f.requests()[beforeCollect:]
	if len(newRequests) != 1 || newRequests[0].path != "/replacement/api/v1/admin/usage/stats" || newRequests[0].account != "" {
		t.Fatalf("replacement collection queried old bound/excluded ID: %+v", newRequests)
	}
	currentArchives, err := restarted.AccountUsageArchives(context.Background(), f.station.ID, 11, 200)
	if err != nil || len(currentArchives) != 0 {
		t.Fatalf("restarted source API exposed old-source archives: %+v err=%v", currentArchives, err)
	}
	if len(f.archives()) != len(original) {
		t.Fatal("source switch removed or recopied old-source archives")
	}
	f.assertOriginalArchives(original)
}

func TestAccountFinancialHistoryPostgresPendingSourceRejectsRatesAndProbe(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", false})
	if err := f.db.Model(&storage.RateSnapshot{}).Where("id = ?", f.rate.ID).Update("ratio", .2).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Model(&storage.RelayAccount{}).Where("relay_station_id = ?", f.station.ID).Updates(map[string]any{"type": "apikey", "rate_multiplier": .2}).Error; err != nil {
		t.Fatal(err)
	}
	svc := f.service()
	before := f.collect(svc)
	f.assertUsage(before, 4, 10, 0, 1)
	originalArchives, originalMirror := f.archives(), f.mirror()
	oldURL, newURL := f.station.BaseURL, f.server.URL+"/replacement"
	if _, err := svc.Update(f.station.ID, UpdateInput{BaseURL: &newURL}); err != nil {
		t.Fatal(err)
	}
	beforeRequests := len(f.requests())
	for name, call := range map[string]func() error{
		"rates": func() error { return svc.SyncRates(context.Background(), f.station.ID) },
		"probe": func() error { return svc.ProbeAccount(context.Background(), f.station.ID, 11) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "来源已变更") {
			t.Fatalf("%s must reject an unsynchronized source before any remote request: %v", name, err)
		}
	}
	if len(f.requests()) != beforeRequests || !reflect.DeepEqual(f.mirror(), originalMirror) {
		t.Fatal("pending-source rates/probe contacted an upstream or modified the old mirror")
	}
	if _, err := svc.Update(f.station.ID, UpdateInput{BaseURL: &oldURL}); err != nil {
		t.Fatal(err)
	}
	if got := f.collect(svc); !reflect.DeepEqual(got, before) {
		t.Fatalf("returning to the original source changed its confirmed .2 cost: got=%+v want=%+v", got, before)
	}
	f.assertOriginalArchives(originalArchives)
}

func TestAccountFinancialHistoryPostgresCostOverrideVersionsAndTombstone(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", false})
	svc := f.service()
	f.assertUsage(f.collect(svc), 5, 10, 0, 1)
	original := f.archives()
	newRate := storage.RateSnapshot{ChannelID: f.channel.ID, ModelName: "operator-new-group", Ratio: .5, Source: storage.RateSnapshotSourceManual, FirstSeenAt: f.until, LastSeenAt: f.until}
	if err := f.db.Create(&newRate).Error; err != nil {
		t.Fatal(err)
	}
	override := &storage.RelayAccountCostOverride{Mode: "channel_group", MonitorChannelID: &f.channel.ID, UpstreamGroup: newRate.ModelName}
	if err := svc.SetAccountCostOverrides(context.Background(), f.station.ID, []int64{11}, override); err != nil {
		t.Fatal(err)
	}
	f.assertUsage(f.collect(svc), 10, 10, 0, 1)
	rows := f.bindings()
	if len(rows) != 2 || rows[0].ValidUntil == nil || rows[0].CostMultiplier == nil || *rows[0].CostMultiplier != .25 || rows[1].ValidUntil != nil || rows[1].UpstreamGroup != newRate.ModelName || rows[1].CostMultiplier == nil || *rows[1].CostMultiplier != .5 {
		t.Fatalf("setting an override failed to retain the original financial version: %+v", rows)
	}
	if err := svc.SetAccountCostOverrides(context.Background(), f.station.ID, []int64{11}, nil); err != nil {
		t.Fatal(err)
	}
	rows = f.bindings()
	if len(rows) != 3 || rows[1].ValidUntil == nil || rows[2].ValidUntil != nil || rows[2].Evidence != "auto_link" || rows[2].CostMultiplier == nil || *rows[2].CostMultiplier != .42 {
		t.Fatalf("clearing an override did not preserve old versions and capture current automatic cost: %+v", rows)
	}
	f.assertUsage(f.collect(svc), 8.4, 10, 0, 1)
	allArchives := f.archives()
	if len(allArchives) != 3 {
		t.Fatalf("financial attribution changes must append distinct archive evidence: %+v", allArchives)
	}
	station, err := f.repo.FindByID(f.station.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.markAccountFinancialDeleted(context.Background(), *station, 11); err != nil {
		t.Fatal(err)
	}
	before := f.bindings()
	beforeRequests := len(f.requests())
	if err := svc.SetAccountCostOverrides(context.Background(), f.station.ID, []int64{11}, override); err == nil || !strings.Contains(err.Error(), "快照已过期") {
		t.Fatalf("a tombstoned account in the stale mirror accepted a new operator binding: %v", err)
	}
	if !reflect.DeepEqual(f.bindings(), before) || len(f.requests()) != beforeRequests {
		t.Fatal("rejected tombstone override changed durable versions or made a remote request")
	}
	f.assertOriginalArchives(original)
	f.assertOriginalArchives(allArchives)
}

func TestAccountFinancialHistoryPostgresGroupsDoNotArchiveAccountNames(t *testing.T) {
	for _, mode := range []string{"auto_link", "exact_host", "channel_group"} {
		t.Run(mode, func(t *testing.T) {
			accountName := strings.Repeat("测", 100)
			f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, accountName, false})
			if err := f.repo.DeleteCostOverride(f.station.ID, 11); err != nil {
				t.Fatal(err)
			}
			group, expected := accountName, ""
			if mode == "channel_group" {
				group = strings.Repeat("财务组", 80)
				digest := sha256.Sum256([]byte(group))
				expected = "group-sha256:" + hex.EncodeToString(digest[:])
				if err := f.db.Model(&storage.RateSnapshot{}).Where("id = ?", f.rate.ID).Update("model_name", group).Error; err != nil {
					t.Fatal(err)
				}
				override := storage.RelayAccountCostOverride{RelayStationID: f.station.ID, RelayAccountExternalID: 11, Mode: mode, MonitorChannelID: &f.channel.ID, UpstreamGroup: group}
				if err := f.repo.UpsertCostOverride(&override); err != nil {
					t.Fatal(err)
				}
			} else if mode == "exact_host" {
				// Exact host matching applies to automatic channels. A derived
				// relay-account rate name is still display metadata only.
				if err := f.db.Model(&f.channel).Update("balance_mode", storage.BalanceModeAuto).Error; err != nil {
					t.Fatal(err)
				}
				id := int64(11)
				rate := storage.RateSnapshot{ChannelID: f.channel.ID, ModelName: accountName, Ratio: .42, Source: storage.RateSnapshotSourceRelayAccount, RelayStationID: &f.station.ID, RelayAccountExternalID: &id, FirstSeenAt: f.until, LastSeenAt: f.until}
				if err := f.db.Create(&rate).Error; err != nil {
					t.Fatal(err)
				}
			}
			svc := f.service()
			if mode == "auto_link" {
				if err := svc.ReconcileManualChannelLinks(); err != nil {
					t.Fatal(err)
				}
			}
			wantCost := 8.4
			if mode == "channel_group" {
				wantCost = 5
			}
			f.assertUsage(f.collect(svc), wantCost, 10, 0, 1)
			for _, binding := range f.bindings() {
				if binding.UpstreamGroup != expected || strings.Contains(binding.UpstreamGroup, accountName) || len(binding.UpstreamGroup) > storage.MaxRelayAccountFinancialGroupBytes {
					t.Fatalf("financial history retained a derived account name or unsafe explicit group: %+v", binding)
				}
			}
			for _, archive := range f.archives() {
				if archive.UpstreamGroup != expected || strings.Contains(archive.UpstreamGroup, accountName) || archive.BaseCost != 20 || archive.AccountCost != 999 || archive.UserCharge != 10 || !archive.CostsComplete {
					t.Fatalf("group normalization lost raw money or retained an account name: %+v", archive)
				}
			}
		})
	}
}

// Wait for the actual mutex wait state, rather than guessing a scheduling delay.
// The goroutine has crossed the caller's channel barrier before this is used.
func waitFinancialHistoryMutex(t *testing.T, method string, exited <-chan struct{}) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	buffer := make([]byte, 1<<20)
	for {
		select {
		case <-exited:
			t.Fatalf("%s completed while accountFinancialMu was still held", method)
		case <-deadline.C:
			t.Fatalf("%s never reached the financial mutex barrier", method)
		default:
		}
		stacks := string(buffer[:runtime.Stack(buffer, true)])
		for _, stack := range strings.Split(stacks, "\n\n") {
			if strings.Contains(stack, "(*Service)."+method+"(") && strings.Contains(stack, "Mutex).lockSlow(") {
				return
			}
		}
		runtime.Gosched()
	}
}

func TestAccountFinancialHistoryMarkTimestampFollowsLockRelease(t *testing.T) {
	store := &memoryAccountFinancialStore{}
	svc := &Service{accountFinancialStore: store}
	station := storage.RelayStation{ID: 71, BaseURL: "https://mutex-fixture.example.test"}
	svc.accountFinancialMu.Lock()
	locked := true
	defer func() {
		if locked {
			svc.accountFinancialMu.Unlock()
		}
	}()
	entered, exited := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		defer close(exited)
		close(entered)
		done <- svc.markAccountFinancialDeleted(context.Background(), station, 11)
	}()
	<-entered
	waitFinancialHistoryMutex(t, "markAccountFinancialDeleted", exited)
	store.mu.Lock()
	called := len(store.deletions)
	store.mu.Unlock()
	if called != 0 {
		t.Fatal("deletion store was reached before the financial lock was released")
	}
	releasedAt := time.Now().UTC()
	svc.accountFinancialMu.Unlock()
	locked = false
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.deletions) != 1 || store.deletions[0].at.Before(releasedAt) {
		t.Fatalf("deletion timestamp was generated before acquiring the financial lock: deletions=%+v release boundary=%s", store.deletions, releasedAt)
	}
}

func TestAccountFinancialHistoryPostgresPrepareWaitsForMirrorGeneration(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "first", false})
	svc := f.service()
	old, err := svc.PrepareChannelStatistics(context.Background(), []storage.Channel{f.channel})
	if err != nil {
		t.Fatal(err)
	}
	svc.accountFinancialMu.Lock()
	locked := true
	defer func() {
		if locked {
			svc.accountFinancialMu.Unlock()
		}
	}()
	entered, exited := make(chan struct{}), make(chan struct{})
	type prepared struct {
		inputs ChannelStatisticsInputs
		err    error
	}
	done := make(chan prepared, 1)
	go func() {
		defer close(exited)
		close(entered)
		inputs, err := svc.PrepareChannelStatistics(context.Background(), []storage.Channel{f.channel})
		done <- prepared{inputs, err}
	}()
	<-entered
	waitFinancialHistoryMutex(t, "PrepareChannelStatistics", exited)
	// Model a writer committing all same-source mirror fields while owning the
	// financial lock. The reader cannot observe the intermediate generation.
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&storage.RelayAccount{}).Where("relay_station_id = ? AND external_id = ?", f.station.ID, 11).Updates(map[string]any{"user_charge_excluded": true, "rate_multiplier": .6, "rate_source": "upstream_probe"}).Error; err != nil {
			return err
		}
		return tx.Model(&storage.RateSnapshot{}).Where("id = ?", f.rate.ID).Update("ratio", .5).Error
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		t.Fatalf("Prepare completed before the writer released the financial lock: %+v", result)
	default:
	}
	svc.accountFinancialMu.Unlock()
	locked = false
	result := <-done
	if result.err != nil {
		t.Fatal(result.err)
	}
	fresh, err := svc.PrepareChannelStatistics(context.Background(), []storage.Channel{f.channel})
	if err != nil {
		t.Fatal(err)
	}
	if result.inputs.ScopeHash == old.ScopeHash || !reflect.DeepEqual(result.inputs, fresh) {
		t.Fatalf("Prepare returned stale or mixed local generations: old=%s blocked=%+v fresh=%+v", old.ScopeHash, result.inputs, fresh)
	}
	usage, err := svc.CollectChannelStatistics(context.Background(), result.inputs, f.since, f.until)
	if err != nil {
		t.Fatal(err)
	}
	f.assertUsage(usage, 10, 0, 10, 1)
}

func TestAccountFinancialHistoryPostgresWarmUsageCachesFollowSourceAndCredentials(t *testing.T) {
	f := newFinancialHistoryPGFixture(t, financialHistoryPGSeed{11, "source-A-account", true})
	aTotal, bTotal := 5.0, 9.0
	f.upstream.mu.Lock()
	f.upstream.sources[""].legacyStats = true
	f.upstream.sources[""].total = &aTotal
	f.upstream.sources[""].money[11] = financialHistoryPGMoney{5, 20, 500}
	f.upstream.sources["/replacement"] = &financialHistoryPGSource{
		accounts: map[int64]map[string]any{11: {"id": 11, "name": "source-B-same-id", "platform": "openai", "type": "oauth", "status": "active", "schedulable": true, "credentials": map[string]any{"base_url": "https://cache-replacement-upstream.example.test"}}},
		money:    map[int64]financialHistoryPGMoney{11: {9, 18, 900}}, deleteFail: map[int64]bool{}, legacyStats: true, total: &bTotal,
	}
	f.upstream.mu.Unlock()
	svc := f.service()
	ctx := context.Background()
	since := time.Date(f.until.Year(), f.until.Month(), f.until.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	const rangeName = "yesterday"
	channels := []storage.Channel{f.channel}
	readViews := func(owner uint, cost, charge, excluded, total float64) {
		t.Helper()
		usage, err := svc.ChannelUsageTotals(ctx, channels, rangeName, since)
		if err != nil {
			t.Fatal(err)
		}
		for _, channel := range channels {
			got := usage[channel.ID]
			if channel.ID == owner {
				if !got.Complete || got.Cost != cost || got.UserCharge != charge || got.MatchedAccountCount != 1 {
					t.Fatalf("legacy channel view reused another source's cached account amounts: channel=%d got=%+v want cost=%v charge=%v", channel.ID, got, cost, charge)
				}
			} else if !got.Complete || got.Cost != 0 || got.UserCharge != 0 || got.MatchedAccountCount != 0 {
				t.Fatalf("a previous source retained ownership in the current legacy view: channel=%d total=%+v", channel.ID, got)
			}
		}
		excludedResult, err := svc.ExcludedUserCharge(ctx, rangeName, since)
		if err != nil || excludedResult.Failed != 0 || excludedResult.Total != excluded {
			t.Fatalf("excluded view reused another source's exclusion/account amount: got=%+v err=%v want=%v", excludedResult, err, excluded)
		}
		stationTotal, err := svc.UsageTotal(ctx, f.station.ID, rangeName, since)
		if err != nil || stationTotal.UserCharge != total {
			t.Fatalf("station total reused another source's aggregate cache: got=%+v err=%v want=%v", stationTotal, err, total)
		}
	}
	cacheEntries := func(station storage.RelayStation, expected float64) map[string]usageCacheEntry {
		t.Helper()
		accountKey := stationUsageCacheKey(station, accountUsageCacheKey(station.ID, rangeName, since, []int64{11}))
		totalKey := stationUsageCacheKey(station, usageCacheKey("total", station.ID, rangeName, since))
		svc.usageMu.Lock()
		defer svc.usageMu.Unlock()
		entries := make(map[string]usageCacheEntry, 2)
		for _, key := range []string{accountKey, totalKey} {
			entry, exists := svc.usageCache[key]
			if !exists || !entry.ExpiresAt.After(time.Now()) || entry.Summary.UserCharge != expected {
				t.Fatalf("missing expected warm source/credential cache: key=%q exists=%v entry=%+v want=%v", key, exists, entry, expected)
			}
			entries[key] = entry
		}
		return entries
	}
	assertRetained := func(entries map[string]usageCacheEntry) {
		t.Helper()
		svc.usageMu.Lock()
		defer svc.usageMu.Unlock()
		for key, want := range entries {
			if got, exists := svc.usageCache[key]; !exists || !reflect.DeepEqual(got, want) {
				t.Fatalf("another source/credential overwrote or removed an old warm cache: key=%q exists=%v got=%+v want=%+v", key, exists, got, want)
			}
		}
	}
	aStation, err := f.repo.FindByID(f.station.ID)
	if err != nil {
		t.Fatal(err)
	}
	readViews(f.channel.ID, 5, 0, 5, 5)
	warmA := cacheEntries(*aStation, 5)
	if len(f.requests()) != 2 {
		t.Fatalf("legacy channel and exclusion views did not share the warmed account cache: %+v", f.requests())
	}
	readViews(f.channel.ID, 5, 0, 5, 5)
	if len(f.requests()) != 2 {
		t.Fatal("unchanged source did not reuse both warm account and aggregate caches")
	}

	newURL := f.server.URL + "/replacement"
	if _, err := svc.Update(f.station.ID, UpdateInput{BaseURL: &newURL}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncSnapshot(ctx, f.station.ID); err != nil {
		t.Fatal(err)
	}
	mirror, overrides := f.mirror(), []storage.RelayAccountCostOverride{}
	if err := f.db.Where("relay_station_id = ?", f.station.ID).Find(&overrides).Error; err != nil {
		t.Fatal(err)
	}
	if len(mirror) != 1 || mirror[0].ExternalID != 11 || mirror[0].UserChargeExcluded || len(overrides) != 0 {
		t.Fatalf("complete source replacement inherited old same-ID exclusions/overrides: mirror=%+v overrides=%+v", mirror, overrides)
	}
	channelY := storage.Channel{Name: "replacement-cache-owner", Type: storage.ChannelTypeSub2API, SiteURL: mirror[0].BaseURL, Username: "fixture", PasswordCipher: "unused", BalanceMode: storage.BalanceModeManual, MonitorEnabled: true, RechargeMultiplier: 1}
	if err := f.db.Create(&channelY).Error; err != nil {
		t.Fatal(err)
	}
	rate := storage.RateSnapshot{ChannelID: channelY.ID, ModelName: "replacement-cache-group", Ratio: .5, Source: storage.RateSnapshotSourceManual, FirstSeenAt: f.until, LastSeenAt: f.until}
	if err := f.db.Create(&rate).Error; err != nil {
		t.Fatal(err)
	}
	override := storage.RelayAccountCostOverride{RelayStationID: f.station.ID, RelayAccountExternalID: 11, Mode: "channel_group", MonitorChannelID: &channelY.ID, UpstreamGroup: rate.ModelName}
	svc.accountFinancialMu.Lock()
	err = f.repo.UpsertCostOverride(&override)
	svc.accountFinancialMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ObserveAccountFinancialHistory(ctx); err != nil {
		t.Fatal(err)
	}
	channels = append(channels, channelY)
	bStation, err := f.repo.FindByID(f.station.ID)
	if err != nil {
		t.Fatal(err)
	}
	if accountFinancialSourceKey(aStation.BaseURL) == accountFinancialSourceKey(bStation.BaseURL) || bStation.FinancialSourceKey != accountFinancialSourceKey(bStation.BaseURL) {
		t.Fatal("the two fixture endpoint paths did not establish distinct confirmed sources")
	}
	before := len(f.requests())
	readViews(channelY.ID, 9, 9, 0, 9)
	if requests := f.requests()[before:]; len(requests) != 2 || requests[0].path != "/replacement/api/v1/admin/usage/stats" || requests[1].path != "/replacement/api/v1/admin/usage/stats" || requests[0].account != "11" || requests[1].account != "" {
		t.Fatalf("replacement views did not fetch fresh account+aggregate values from B: %+v", requests)
	}
	warmB := cacheEntries(*bStation, 9)
	for key := range warmB {
		if _, exists := warmA[key]; exists {
			t.Fatalf("source switch reused an A account/total cache key: %s", key)
		}
	}
	assertRetained(warmA)

	// Rotate only the credential at B. Warm A and B keys remain evidence of
	// their own reads; the same endpoint with a new credential gets new keys.
	newCredential := "financial-fixture-rotated-key"
	if _, err := svc.Update(f.station.ID, UpdateInput{APIKey: &newCredential}); err != nil {
		t.Fatal(err)
	}
	rotatedStation, err := f.repo.FindByID(f.station.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rotatedStation.APIKeyCipher == bStation.APIKeyCipher || accountFinancialSourceKey(rotatedStation.BaseURL) != accountFinancialSourceKey(bStation.BaseURL) {
		t.Fatal("fixture rotation did not isolate the credential while preserving source")
	}
	rotatedTotal := 11.0
	f.upstream.mu.Lock()
	f.upstream.sources["/replacement"].apiKey = newCredential
	f.upstream.sources["/replacement"].money[11] = financialHistoryPGMoney{11, 22, 1100}
	f.upstream.sources["/replacement"].total = &rotatedTotal
	f.upstream.mu.Unlock()
	before = len(f.requests())
	readViews(channelY.ID, 11, 11, 0, 11)
	if len(f.requests()) != before+2 {
		t.Fatal("credential rotation reused old account or aggregate cache instead of reading the new credential scope")
	}
	warmRotated := cacheEntries(*rotatedStation, 11)
	for key := range warmRotated {
		if _, exists := warmB[key]; exists {
			t.Fatalf("credential rotation reused a B account/total cache key: %s", key)
		}
		if _, exists := warmA[key]; exists {
			t.Fatalf("credential rotation reused an A account/total cache key: %s", key)
		}
	}
	assertRetained(warmA)
	assertRetained(warmB)
}
