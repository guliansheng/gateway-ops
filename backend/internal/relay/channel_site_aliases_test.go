package relay

import (
	"context"
	"database/sql/driver"
	"reflect"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestChannelSiteAliasMatchingIsExactAndGlobal(t *testing.T) {
	channels := []storage.Channel{
		{ID: 1, SiteURL: "https://flownode.eu.cc"},
		{ID: 2, SiteURL: "https://canvas.flownode.eu.cc", SiteAliases: []string{"https://api.canvas.example.net:443/"}},
	}
	for _, tc := range []struct {
		name    string
		channel storage.Channel
		account string
		want    bool
	}{
		{"primary host accepts API path", channels[0], "https://FLOWNODE.eu.cc.:443/v1", true},
		{"configured exact alias accepts any path", channels[1], "https://api.canvas.example.net/v1", true},
		{"alias host normalizes IDN", storage.Channel{ID: 3, SiteURL: "https://primary.example", SiteAliases: []string{"xn--bcher-kva.de"}}, "https://BÜCHER.de.:443/v1", true},
		{"child host does not match parent", channels[0], "https://canvas.flownode.eu.cc/v1", false},
		{"parent host does not match child", channels[1], "https://flownode.eu.cc/v1", false},
		{"sibling does not match", channels[0], "https://other.flownode.eu.cc/v1", false},
		{"lookalike does not match", channels[0], "https://flownode.eu.cc.evil.test/v1", false},
		{"nondefault port stays distinct", storage.Channel{ID: 4, SiteURL: "https://primary.example", SiteAliases: []string{"api.example.net:8443"}}, "https://api.example.net:443/v1", false},
		{"alias containing a path fails closed", storage.Channel{ID: 5, SiteURL: "https://primary.example", SiteAliases: []string{"api.example.net/v1"}}, "https://api.example.net/v1", false},
		{"invalid account URL fails closed", channels[1], "https://user:pass@api.canvas.example.net", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := channelMatchesAccountBaseURL(tc.channel, tc.account); got != tc.want {
				t.Fatalf("channelMatchesAccountBaseURL(%q, %q)=%v, want %v", tc.channel.SiteURL, tc.account, got, tc.want)
			}
		})
	}
	if id, ok := uniqueChannelForAccountBaseURL(channels, "https://canvas.flownode.eu.cc/v1"); !ok || id != 2 {
		t.Fatalf("primary host unique match = %d,%v; want channel 2", id, ok)
	}
	ambiguous := []storage.Channel{
		{ID: 10, SiteURL: "https://primary.one", SiteAliases: []string{"shared.example"}},
		{ID: 20, SiteURL: "https://primary.two", SiteAliases: []string{"https://SHARED.example.:443/"}},
	}
	if id, ok := uniqueChannelForAccountBaseURL(ambiguous, "https://shared.example/v1"); ok {
		t.Fatalf("globally ambiguous alias picked channel %d", id)
	}
	if id, ok := uniqueAutomaticChannelForAccountBaseURL(ambiguous, "https://shared.example/v1"); ok {
		t.Fatalf("manual-only ambiguous aliases picked channel %d", id)
	}
}

func TestChannelSiteAliasConfigurationChangesStatisticsScope(t *testing.T) {
	channel := storage.Channel{ID: 1, SiteURL: "https://primary.example", SiteAliases: []string{"https://API.example.net.:443/"}, BalanceMode: storage.BalanceModeAuto, MonitorEnabled: true}
	hash := func(ch storage.Channel) string {
		t.Helper()
		got, err := channelStatisticsScopeHash([]storage.Channel{ch}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	original := hash(channel)
	canonical := channel
	canonical.SiteAliases = []string{"api.example.net"}
	if got := hash(canonical); got != original {
		t.Fatalf("canonical-equivalent alias changed scope: %s != %s", got, original)
	}
	changed := channel
	changed.SiteAliases = []string{"different.example.net"}
	if got := hash(changed); got == original {
		t.Fatal("changed alias did not invalidate statistics scope")
	}
	clear := channel
	clear.SiteAliases = []string{}
	if got := hash(clear); got == original {
		t.Fatal("cleared aliases did not invalidate statistics scope")
	}
}

func TestPrepareChannelStatisticsCopiesSiteAliases(t *testing.T) {
	const apiKey = "fixture-private-key"
	cipher, err := crypto.NewCipher("channel-alias-fixture-cipher")
	if err != nil {
		t.Fatal(err)
	}
	key, err := cipher.Encrypt(apiKey)
	if err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, query string, _ []driver.NamedValue) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("SQL lost caller context")
		}
		if query == "" {
			t.Error("empty query")
		}
	}
	repo, _ := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `SELECT id, base_url, api_key_cipher, financial_source_key FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher", "financial_source_key"}, rows: [][]driver.Value{{int64(1), "https://station.fixture", key, ""}}, check: check},
		degradationRunSQLStep{contains: `SELECT relay_station_id, external_id, base_url, user_charge_excluded, rate_multiplier, rate_source FROM "relay_accounts"`, columns: []string{"relay_station_id", "external_id", "base_url", "user_charge_excluded", "rate_multiplier", "rate_source"}},
		degradationRunSQLStep{contains: `SELECT relay_station_id, relay_account_external_id, mode, monitor_channel_id, upstream_group, manual_multiplier FROM "relay_account_cost_overrides"`, columns: []string{"relay_station_id", "relay_account_external_id", "mode", "monitor_channel_id", "upstream_group", "manual_multiplier"}},
	)
	service := NewService(repo, cipher)
	service.client.Transport = statisticsNoHTTPTransport{t}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	input := []storage.Channel{{ID: 1, SiteURL: "https://primary.example", SiteAliases: []string{"alias.example"}, MonitorEnabled: true}}
	inputs, err := service.PrepareChannelStatistics(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inputs.channels[0].SiteAliases, input[0].SiteAliases) {
		t.Fatalf("prepared channel lost aliases: got=%v want=%v", inputs.channels[0].SiteAliases, input[0].SiteAliases)
	}
	input[0].SiteAliases[0] = "mutated.example"
	if inputs.channels[0].SiteAliases[0] != "alias.example" {
		t.Fatal("prepared projection aliases share caller backing array")
	}
	if len(inputs.ScopeHash) != 64 {
		t.Fatalf("missing stable scope: %q", inputs.ScopeHash)
	}
}
