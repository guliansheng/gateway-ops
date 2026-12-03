package api

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newManagementReadAPISQL(t *testing.T, steps ...degradationAPISQLStep) *gin.Engine {
	t.Helper()
	state := &degradationAPISQL{t: t, steps: steps}
	sqlDB := sql.OpenDB(degradationAPIConnector{state: state})
	t.Cleanup(func() {
		_ = sqlDB.Close()
		if len(state.steps) != 0 || state.commits != 0 || state.rollbacks != 0 {
			t.Errorf("management read left %d queries or wrote a transaction", len(state.steps))
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	stations, rates := storage.NewRelayStations(db), storage.NewRates(db)
	d := &Deps{DB: db, Channels: storage.NewChannels(db), Rates: rates, RelayStations: stations, Relay: relay.NewService(stations, nil, rates)}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRelayStations(r.Group("/api"), d)
	return r
}

func TestManagementStationListKeepsJSONAndEmptyArray(t *testing.T) {
	for _, populated := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "configured"}[populated], func(t *testing.T) {
			step := degradationAPISQLStep{
				contains: "AS api_key_configured",
				columns:  []string{"id", "name", "base_url", "api_key_configured", "auto_adjust_enabled", "auto_priority_recall_minutes", "new_account_model_type_match_mode", "new_account_model_type_match_pattern"},
			}
			if populated {
				step.rows = [][]driver.Value{{int64(7), "fixture", "https://fixture.invalid", true, true, int64(25), "regex", "^fixture$"}}
			}
			r := newManagementReadAPISQL(t, step)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("station list status: %d", w.Code)
			}
			var envelope struct {
				Data []relayStationSummary `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data == nil {
				t.Fatalf("station list contract: %s (%v)", w.Body.String(), err)
			}
			if !populated && len(envelope.Data) != 0 {
				t.Fatal("empty station list not []")
			}
			if populated {
				want := stationSummary(&storage.RelayStation{ID: 7, Name: "fixture", BaseURL: "https://fixture.invalid", APIKeyCipher: "fixture-only", AutoAdjustEnabled: true, AutoPriorityRecallMinutes: 25, NewAccountModelTypeMatchMode: "regex", NewAccountModelTypeMatchPattern: "^fixture$"})
				if len(envelope.Data) != 1 || !reflect.DeepEqual(envelope.Data[0], want) {
					t.Fatalf("changed station summary: %+v", envelope.Data)
				}
			}
			for _, forbidden := range []string{"api_key_cipher", "dynamic_monitor_state", "user_risk_config_json", "fixture-only"} {
				if strings.Contains(w.Body.String(), forbidden) {
					t.Fatal("unused/private field exposed")
				}
			}
		})
	}
}

func managementOverviewReadSteps(t *testing.T, batchErr error) []degradationAPISQLStep {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	steps := []degradationAPISQLStep{
		{contains: `FROM "relay_stations"`, columns: []string{"id", "name"}, rows: [][]driver.Value{{int64(1), "fixture"}}},
		{contains: `FROM "relay_groups"`, columns: []string{"id", "external_id", "name", "rate_multiplier"}, rows: [][]driver.Value{{int64(1), int64(11), "first", 2.0}, {int64(2), int64(12), "second", 3.0}}},
		{contains: `FROM "relay_channels"`, columns: []string{"id", "external_id", "name", "pricing_models_json", "pricing_model_count"}, rows: [][]driver.Value{{int64(5), int64(100), "first", `["model"]`, int64(1)}, {int64(6), int64(200), "second", "[]", int64(0)}}},
		{contains: `FROM "relay_channel_groups"`, columns: []string{"relay_channel_id", "relay_group_id"}, rows: [][]driver.Value{{int64(5), int64(1)}, {int64(6), int64(2)}, {int64(5), int64(2)}, {int64(999), int64(2)}}},
		{contains: `FROM "relay_channel_mappings"`, columns: []string{"relay_channel_external_id", "monitor_channel_id", "upstream_group"}, rows: [][]driver.Value{{int64(100), int64(10), "premium"}, {int64(200), int64(30), "mapped-only"}}},
		{contains: `FROM "channels"`, columns: []string{"id", "name", "type"}, rows: [][]driver.Value{{int64(10), "monitored", "newapi"}, {int64(20), "empty", "newapi"}}},
		// Risks remains independent; no accounts/overrides in this read-only fixture.
		{contains: `FROM "relay_groups"`, columns: []string{"id"}},
		{contains: `FROM "relay_accounts"`, columns: []string{"id"}},
		{contains: `FROM "relay_account_groups"`, columns: []string{"relay_account_id"}},
		{contains: `FROM "relay_account_cost_overrides"`, columns: []string{"id"}},
	}
	for i := 0; i < 3; i++ {
		steps = append(steps, degradationAPISQLStep{contains: `FROM "relay_account_adjustment_logs"`, columns: []string{"id"}})
	}
	steps = append(steps, degradationAPISQLStep{
		contains: `FROM "rate_snapshots" WHERE channel_id IN`,
		columns:  []string{"channel_id", "model_name", "ratio", "last_seen_at"},
		rows:     [][]driver.Value{{int64(10), "premium", 0.5, at}, {int64(10), "standard", 0.7, at}, {int64(30), "mapped-only", 1.25, at}},
		err:      batchErr,
		check: func(query string, args []driver.NamedValue) {
			if len(args) != 3 || args[0].Value != int64(10) || args[1].Value != int64(20) || args[2].Value != int64(30) {
				t.Fatalf("overview batch not deduplicated/scoped: %s (%v)", query, args)
			}
		},
	})
	return steps
}

func TestManagementOverviewBatchPreservesMappingsAndOrder(t *testing.T) {
	r := newManagementReadAPISQL(t, managementOverviewReadSteps(t, nil)...)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("overview status: %d (%s)", w.Code, w.Body.String())
	}
	var envelope struct {
		Data relayOverview `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	data := envelope.Data
	if len(data.MonitorChannels) != 2 || !reflect.DeepEqual(data.MonitorChannels[0].Groups, []string{"premium", "standard"}) || data.MonitorChannels[1].Groups == nil || len(data.MonitorChannels[1].Groups) != 0 {
		t.Fatalf("channel options order/empty array: %+v", data.MonitorChannels)
	}
	if len(data.Groups) != 2 || len(data.Groups[0].Channels) != 1 || len(data.Groups[1].Channels) != 2 || data.Groups[1].Channels[0].ExternalID != 200 || data.Groups[1].Channels[1].ExternalID != 100 {
		t.Fatalf("links lost source order or included missing channel: %+v", data.Groups)
	}
	first, mappedOnly := data.Groups[0].Channels[0], data.Groups[1].Channels[0]
	if first.UpstreamRatio == nil || *first.UpstreamRatio != 0.5 || first.ProfitRatio == nil || *first.ProfitRatio != 1.5 || first.UpstreamLastSeenAt == nil || len(first.PricingModels) != 1 || data.Groups[0].PricedAccountCount != 1 {
		t.Fatal("visible mapping lost price/observation/pricing metadata")
	}
	if mappedOnly.UpstreamRatio == nil || *mappedOnly.UpstreamRatio != 1.25 || mappedOnly.ProfitRatio == nil || *mappedOnly.ProfitRatio != 1.75 {
		t.Fatal("mapping-only channel no longer resolved")
	}
}

func TestManagementOverviewRateReadFailureIsNotEmptySuccess(t *testing.T) {
	r := newManagementReadAPISQL(t, managementOverviewReadSteps(t, errors.New("isolated rate read failure"))...)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1", nil))
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), `"monitor_channels"`) {
		t.Fatalf("rate error became successful empty view: %d (%s)", w.Code, w.Body.String())
	}
}

func TestManagementOverviewRateIDsDeduplicateAndExcludeEmptyMappings(t *testing.T) {
	id1, id2 := uint(1), uint(2)
	got := relayOverviewRateChannelIDs([]storage.Channel{{ID: 1}, {ID: 1}}, []storage.RelayChannelMapping{
		{MonitorChannelID: &id1, UpstreamGroup: "a"}, {MonitorChannelID: &id2, UpstreamGroup: ""}, {MonitorChannelID: &id2, UpstreamGroup: "b"}, {},
	})
	if !reflect.DeepEqual(got, []uint{1, 2}) {
		t.Fatalf("batch ids: %v", got)
	}
}
