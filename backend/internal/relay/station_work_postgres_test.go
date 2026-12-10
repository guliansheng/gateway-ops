package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/gorm"
)

type stationWorkPGFixture struct {
	db      *gorm.DB
	svc     *Service
	station storage.RelayStation
	account storage.RelayAccount
}

func newStationWorkPGFixture(t *testing.T, handler http.HandlerFunc) *stationWorkPGFixture {
	t.Helper()
	db := financialHistoryPostgresDB(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cipher, err := crypto.NewCipher("station-work-isolated-fixture")
	if err != nil {
		t.Fatal(err)
	}
	key, err := cipher.Encrypt("station-work-fixture-key")
	if err != nil {
		t.Fatal(err)
	}
	station := storage.RelayStation{Name: "station-work-fixture", BaseURL: server.URL, APIKeyCipher: key}
	if err := db.Create(&station).Error; err != nil {
		t.Fatal(err)
	}
	cost := .4
	observed := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	account := storage.RelayAccount{RelayStationID: station.ID, ExternalID: 11, Name: "old", BaseURL: "https://provider.fixture.test", Type: "apikey", Platform: "openai", Status: "active", Schedulable: true, Priority: 7, RateMultiplier: &cost, RateSource: "upstream_probe", RateObservedAt: &observed, LatencySamplesJSON: latencyBody(t, 123, 1, observed), SyncedAt: observed}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	svc := NewService(storage.NewRelayStations(db), cipher, nil, nil)
	svc.adminReadInterval = time.Nanosecond
	parsed, _ := url.Parse(server.URL)
	base := server.Client().Transport
	svc.client = &http.Client{Timeout: 5 * time.Second, Transport: degradationTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != parsed.Host || req.URL.Scheme != "http" || req.URL.User != nil {
			t.Errorf("blocked non-fixture request %s", req.URL.Redacted())
			return nil, errors.New("non-fixture request")
		}
		return base.RoundTrip(req)
	}), CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("fixture forbids redirects") }}
	t.Cleanup(svc.StopMonitorBackgroundWork)
	return &stationWorkPGFixture{db, svc, station, account}
}

func stationWorkRespond(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
}

func stationWorkRemote(extra map[string]any) map[string]any {
	return map[string]any{"id": 11, "name": "new-account", "type": "apikey", "platform": "openai", "status": "active", "schedulable": true, "priority": 7, "credentials": map[string]any{"base_url": "https://provider.fixture.test"}, "extra": extra}
}

func stationWorkInventory(w http.ResponseWriter, r *http.Request, extra map[string]any) bool {
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Path {
	case "/api/v1/admin/groups/all":
		stationWorkRespond(w, []any{})
	case "/api/v1/admin/channels", "/api/v1/admin/users":
		stationWorkRespond(w, map[string]any{"items": []any{}, "pages": 1})
	case "/api/v1/admin/accounts":
		stationWorkRespond(w, map[string]any{"items": []any{stationWorkRemote(extra)}, "pages": 1})
	case "/api/v1/admin/accounts/11":
		stationWorkRespond(w, stationWorkRemote(extra))
	case "/api/v1/admin/usage/stats":
		stationWorkRespond(w, map[string]any{})
	case "/api/v1/admin/ops/request-errors":
		stationWorkRespond(w, map[string]any{"items": []any{}, "total": 0})
	default:
		return false
	}
	return true
}

func TestStationWorkPostgresSnapshotAcknowledgesBeforeSlowTelemetry(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	var probeRequests atomic.Int32
	f := newStationWorkPGFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/admin/usage" {
			once.Do(func() { close(entered) })
			<-r.Context().Done()
			return
		}
		if r.Method == http.MethodPost {
			probeRequests.Add(1)
		}
		if !stationWorkInventory(w, r, nil) {
			t.Errorf("unmocked sync route %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := f.svc.Sync(ctx, f.station.ID); err != nil {
		t.Fatal("inventory waited for optional telemetry:", err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("background telemetry did not start")
	}
	if err := f.svc.Sync(ctx, f.station.ID); err != nil {
		t.Fatal("second inventory waited for running telemetry:", err)
	}
	got, err := f.svc.stations.FindAccountByExternalID(f.station.ID, 11)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != f.account.ID || got.Name != "new-account" || got.LatencySamplesJSON != f.account.LatencySamplesJSON || got.RateMultiplier == nil || *got.RateMultiplier != *f.account.RateMultiplier || !got.RateObservedAt.Equal(*f.account.RateObservedAt) {
		t.Fatalf("inventory failed to preserve confirmed identity/metrics/cost: %+v", got)
	}
	if probeRequests.Load() != 0 {
		t.Fatal("manual inventory triggered billing probe")
	}
}

func TestStationWorkPostgresProbeAllowsInventoryAndCommitsOnlyRates(t *testing.T) {
	probeEntered, releaseProbe := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(releaseProbe) })
	at := time.Now().UTC().Truncate(time.Microsecond)
	extra := map[string]any{"upstream_billing_probe": map[string]any{"status": "ok", "data": map[string]any{"resolved_rate_multiplier": .2, "observed_at": at.Format(time.RFC3339Nano)}}}
	f := newStationWorkPGFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/accounts/upstream-billing-probe/batch" {
			close(probeEntered)
			select {
			case <-releaseProbe:
			case <-r.Context().Done():
				return
			}
			stationWorkRespond(w, map[string]any{"results": []any{}})
			return
		}
		if r.URL.Path == "/api/v1/admin/usage" {
			stationWorkRespond(w, map[string]any{"items": []any{}})
			return
		}
		if !stationWorkInventory(w, r, extra) {
			t.Errorf("unmocked probe route %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	})
	f.svc.StopMonitorBackgroundWork() // This case isolates the independent billing phase.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	probeDone := make(chan error, 1)
	go func() { probeDone <- f.svc.ProbeAccount(ctx, f.station.ID, 11) }()
	select {
	case <-probeEntered:
	case <-ctx.Done():
		t.Fatal("probe did not start")
	}
	if err := f.svc.Sync(ctx, f.station.ID); err != nil {
		t.Fatal("inventory queued behind billing POST:", err)
	}
	if err := f.db.Model(&storage.RelayAccount{}).Where("id = ?", f.account.ID).Updates(map[string]any{"schedulable": false, "priority": 99, "name": "operator-new-name"}).Error; err != nil {
		t.Fatal(err)
	}
	once.Do(func() { close(releaseProbe) })
	select {
	case err := <-probeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("probe commit did not finish")
	}
	got, err := f.svc.stations.FindAccountByExternalID(f.station.ID, 11)
	if err != nil {
		t.Fatal(err)
	}
	if got.Schedulable || got.Priority != 99 || got.Name != "operator-new-name" || got.RateMultiplier == nil || *got.RateMultiplier != .2 {
		t.Fatalf("probe overwrote non-rate fields or lost current rate: %+v", got)
	}
}

func TestStationWorkPostgresSnapshotProviderChangesDoNotInheritCosts(t *testing.T) {
	for _, field := range []string{"base_url", "type", "platform"} {
		for _, known := range []bool{false, true} {
			name := field + "/unknown-cost"
			if known {
				name = field + "/older-valid-cost"
			}
			t.Run(name, func(t *testing.T) {
				var extra map[string]any
				f := newStationWorkPGFixture(t, func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/accounts" {
						remote := stationWorkRemote(extra)
						switch field {
						case "base_url":
							remote["credentials"] = map[string]any{"base_url": "https://replacement.fixture.test"}
						case "type":
							remote["type"] = "oauth"
						case "platform":
							remote["platform"] = "anthropic"
						}
						stationWorkRespond(w, map[string]any{"items": []any{remote}, "pages": 1})
						return
					}
					if !stationWorkInventory(w, r, nil) {
						t.Errorf("unmocked provider-change route %s %s", r.Method, r.URL.Path)
						w.WriteHeader(400)
					}
				})
				f.svc.StopMonitorBackgroundWork()
				older := f.account.RateObservedAt.Add(-time.Hour)
				if known {
					extra = map[string]any{"upstream_billing_probe": map[string]any{"status": "ok", "data": map[string]any{"resolved_rate_multiplier": .8, "observed_at": older.Format(time.RFC3339Nano)}}}
				}
				if err := f.db.Model(&f.account).Updates(map[string]any{"model_type": "operator-choice", "user_charge_excluded": true, "cache_hit_rate": .7, "success_rate": .9, "metrics_observed_at": f.account.RateObservedAt}).Error; err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := f.svc.Sync(ctx, f.station.ID); err != nil {
					t.Fatal(err)
				}
				got, err := f.svc.stations.FindAccountByExternalID(f.station.ID, 11)
				if err != nil {
					t.Fatal(err)
				}
				if got.ID == f.account.ID || got.LatencySamplesJSON != "" || got.CacheHitRate != nil || got.SuccessRate != nil || got.MetricsObservedAt != nil {
					t.Fatalf("new provider inherited old identity/telemetry: %+v", got)
				}
				if got.ModelType != "operator-choice" || !got.UserChargeExcluded {
					t.Fatalf("provider change erased operator choices: %+v", got)
				}
				if known {
					if got.RateMultiplier == nil || *got.RateMultiplier != .8 || got.RateObservedAt == nil || !got.RateObservedAt.Equal(older) {
						t.Fatalf("new provider's older valid cost replaced by old provider cost: %+v", got)
					}
				} else if got.RateMultiplier != nil || got.RateSource != "" || got.RateObservedAt != nil {
					t.Fatalf("unknown new provider cost inherited from previous provider: %+v", got)
				}
			})
		}
	}
}

func TestStationWorkPostgresAccountProviderABARejectsOldTelemetry(t *testing.T) {
	provider := "https://replacement.fixture.test"
	f := newStationWorkPGFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/accounts" {
			remote := stationWorkRemote(nil)
			remote["credentials"] = map[string]any{"base_url": provider}
			stationWorkRespond(w, map[string]any{"items": []any{remote}, "pages": 1})
			return
		}
		if !stationWorkInventory(w, r, nil) {
			t.Errorf("unmocked provider ABA route %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
		}
	})
	f.svc.StopMonitorBackgroundWork()
	input := relaySnapshotInput{station: f.station, identities: []storage.RelayAccount{f.account}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.svc.Sync(ctx, f.station.ID); err != nil {
		t.Fatal(err)
	}
	provider = f.account.BaseURL
	if err := f.svc.Sync(ctx, f.station.ID); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	hit := .8
	if err := f.svc.commitSnapshotTelemetry(ctx, input, map[int64]string{11: latencyBody(t, 456, 1, at)}, []storage.AccountTrafficMetrics{{AccountExternalID: 11, CacheHitRate: &hit, ObservedAt: at}}); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.stations.FindAccountByExternalID(f.station.ID, 11)
	if err != nil || got.ID == f.account.ID || got.LatencySamplesJSON != "" || got.MetricsObservedAt != nil || got.RateMultiplier != nil {
		t.Fatalf("provider ABA accepted old background result or cost: %+v err=%v", got, err)
	}
}

func TestStationWorkPostgresChangedManualProbeDoesNotReportSuccess(t *testing.T) {
	for _, field := range []string{"base_url", "type", "platform", "local_identity"} {
		t.Run(field, func(t *testing.T) {
			f := newStationWorkPGFixture(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected probe-commit network %s", r.URL.Path)
				w.WriteHeader(400)
			})
			f.svc.StopMonitorBackgroundWork()
			input := relaySnapshotInput{station: f.station, identities: []storage.RelayAccount{f.account}}
			remote := remoteAccount{ID: 11, Type: f.account.Type, Platform: f.account.Platform, Credentials: remoteAccountCredentials{BaseURL: f.account.BaseURL}}
			switch field {
			case "base_url":
				remote.Credentials.BaseURL = "https://replacement.fixture.test"
			case "type":
				remote.Type = "oauth"
			case "platform":
				remote.Platform = "anthropic"
			case "local_identity":
				if err := f.db.Delete(&f.account).Error; err != nil {
					t.Fatal(err)
				}
				recreated := f.account
				recreated.ID = 0
				if err := f.db.Create(&recreated).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := f.svc.commitRateWork(context.Background(), input, []remoteAccount{remote}, false); !errors.Is(err, errStationWorkStale) {
				t.Fatalf("changed manual probe falsely acknowledged: %v", err)
			}
			got, err := f.svc.stations.FindAccountByExternalID(f.station.ID, 11)
			if err != nil || got.RateMultiplier == nil || *got.RateMultiplier != *f.account.RateMultiplier || !got.RateObservedAt.Equal(*f.account.RateObservedAt) {
				t.Fatalf("stale probe modified confirmed cost: %+v err=%v", got, err)
			}
		})
	}
}

func TestStationWorkPostgresRejectsStaleAndRecreatedTelemetry(t *testing.T) {
	f := newStationWorkPGFixture(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected network %s", r.URL.Path)
		w.WriteHeader(400)
	})
	f.svc.StopMonitorBackgroundWork()
	input := relaySnapshotInput{station: f.station, identities: []storage.RelayAccount{f.account}}
	at := time.Now().UTC().Truncate(time.Microsecond)
	fresh := latencyBody(t, 456, 1, at)
	hit := .8
	metrics := []storage.AccountTrafficMetrics{{AccountExternalID: 11, CacheHitRate: &hit, ObservedAt: at}}
	if err := f.svc.commitSnapshotTelemetry(context.Background(), input, map[int64]string{11: fresh}, metrics); err != nil {
		t.Fatal(err)
	}
	old := metrics[0]
	old.ObservedAt = at.Add(-time.Minute)
	old.CacheHitRate = nil
	if err := f.svc.commitSnapshotTelemetry(context.Background(), input, map[int64]string{11: f.account.LatencySamplesJSON}, []storage.AccountTrafficMetrics{old}); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.stations.FindAccountByExternalID(f.station.ID, 11)
	if err != nil {
		t.Fatal(err)
	}
	if got.LatencySamplesJSON != fresh || got.CacheHitRate == nil || *got.CacheHitRate != hit || !got.MetricsObservedAt.Equal(at) {
		t.Fatalf("old telemetry replaced newer data: %+v", got)
	}
	// A -> B -> A is still a new configuration generation even when the current
	// persisted URL/ciphertext happen to equal the original input.
	f.svc.advanceStationSourceRevision(f.station.ID)
	if err := f.svc.commitSnapshotTelemetry(context.Background(), input, map[int64]string{11: fresh}, metrics); !errors.Is(err, errStationWorkStale) {
		t.Fatalf("old generation accepted: %v", err)
	}
	input.revision = f.svc.stationSourceRevision(f.station.ID)
	if err := f.db.Delete(&f.account).Error; err != nil {
		t.Fatal(err)
	}
	recreated := f.account
	recreated.ID = 0
	recreated.LatencySamplesJSON = ""
	recreated.CacheHitRate = nil
	recreated.MetricsObservedAt = nil
	if err := f.db.Create(&recreated).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.svc.commitSnapshotTelemetry(context.Background(), input, map[int64]string{11: fresh}, metrics); err != nil {
		t.Fatal(err)
	}
	got, err = f.svc.stations.FindAccountByExternalID(f.station.ID, 11)
	if err != nil || got.LatencySamplesJSON != "" || got.MetricsObservedAt != nil {
		t.Fatalf("deleted account result reached new identity: %+v err=%v", got, err)
	}
}
