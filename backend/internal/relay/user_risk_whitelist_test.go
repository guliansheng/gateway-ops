package relay

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestAutoDisableWhitelistNormalizesAndValidates(t *testing.T) {
	original := []int64{42, 7, 42}
	config := DefaultUserRiskConfig()
	config.AutoDisableWhitelistUserIDs = original

	normalized := config.Normalize()
	if want := []int64{7, 42}; !reflect.DeepEqual(normalized.AutoDisableWhitelistUserIDs, want) {
		t.Fatalf("normalized whitelist = %v, want %v", normalized.AutoDisableWhitelistUserIDs, want)
	}
	if want := []int64{42, 7, 42}; !reflect.DeepEqual(original, want) {
		t.Fatalf("source whitelist mutated: %v, want %v", original, want)
	}
	if err := normalized.Validate(); err != nil {
		t.Fatalf("normalized whitelist should validate: %v", err)
	}

	for _, id := range []int64{0, -1, userRiskMaxWhitelistUserID + 1} {
		invalid := DefaultUserRiskConfig()
		invalid.AutoDisableWhitelistUserIDs = []int64{id}
		if err := invalid.Normalize().Validate(); err == nil {
			t.Fatalf("invalid whitelist ID %d was accepted", id)
		}
	}

	tooMany := DefaultUserRiskConfig()
	tooMany.AutoDisableWhitelistUserIDs = make([]int64, userRiskMaxAutoDisableWhitelist+1)
	for i := range tooMany.AutoDisableWhitelistUserIDs {
		tooMany.AutoDisableWhitelistUserIDs[i] = int64(i + 1)
	}
	if err := tooMany.Normalize().Validate(); err == nil {
		t.Fatalf("whitelist with %d IDs was accepted", len(tooMany.AutoDisableWhitelistUserIDs))
	}
}

func TestParseUserRiskConfigFailsSafeWithInvalidWhitelist(t *testing.T) {
	valid := ParseUserRiskConfig(`{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":[42,7,42]}`)
	if !valid.AutoDisableEnabled {
		t.Fatal("valid persisted settings were not preserved")
	}
	if want := []int64{7, 42}; !reflect.DeepEqual(valid.AutoDisableWhitelistUserIDs, want) {
		t.Fatalf("normalized persisted whitelist = %v, want %v", valid.AutoDisableWhitelistUserIDs, want)
	}

	invalid := ParseUserRiskConfig(`{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":[0,-2,42,9007199254740992,42]}`)
	if invalid.AutoDisableEnabled {
		t.Fatal("invalid persisted whitelist enabled automatic disabling")
	}
	if err := invalid.Validate(); err == nil {
		t.Fatal("invalid persisted whitelist unexpectedly validated")
	}

	malformed := ParseUserRiskConfig(`{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":[1}`)
	if malformed.AutoDisableEnabled {
		t.Fatal("malformed persisted policy enabled automatic disabling")
	}
	if len(malformed.AutoDisableWhitelistUserIDs) != 0 {
		t.Fatalf("malformed persisted whitelist = %v, want empty", malformed.AutoDisableWhitelistUserIDs)
	}
}

func TestAutoDisableWhitelistDoesNotChangeRiskScore(t *testing.T) {
	user := remoteUser{ID: 42, Email: "person@example.com", CreatedAt: time.Now().Add(-48 * time.Hour)}
	signals := userRiskSignals{
		SameIPConcurrentUsers: map[int64]int{user.ID: 4},
		SameUserConcurrentIPs: map[int64]int{user.ID: 3},
	}
	base := DefaultUserRiskConfig()
	withWhitelist := base
	withWhitelist.AutoDisableWhitelistUserIDs = []int64{user.ID}

	without := evaluateUserRisk(user, registrationIPInfo{IP: "203.0.113.10", Count: 5}, UserUsageStats{}, signals, base)
	with := evaluateUserRisk(user, registrationIPInfo{IP: "203.0.113.10", Count: 5}, UserUsageStats{}, signals, withWhitelist)
	if !reflect.DeepEqual(with, without) {
		t.Fatalf("whitelist changed risk evaluation: with=%#v without=%#v", with, without)
	}
}

func TestAutoDisableRiskUsersSkipsWhitelistedUsersBeforeDecryptingKey(t *testing.T) {
	service := &Service{}
	station := &storage.RelayStation{ID: 1, BaseURL: "http://127.0.0.1:1"}
	config := DefaultUserRiskConfig()
	config.AutoDisableEnabled = true
	config.AutoDisableThreshold = 80
	config.AutoDisableWhitelistUserIDs = []int64{42}
	config.SuspiciousEmailWeight = 80
	users := []remoteUser{{ID: 42, Role: "user", Status: "active", Email: "protected.a1234@gmail.com"}}

	if err := service.autoDisableRiskUsers(context.Background(), 1, station, users, config, true); err != nil {
		t.Fatalf("whitelisted user should be skipped without decrypting key: %v", err)
	}
}

func TestIsAutoDisableWhitelistedRejectsUnsafeIDs(t *testing.T) {
	whitelist := []int64{42, userRiskMaxWhitelistUserID + 1}
	if !isAutoDisableWhitelisted(42, whitelist) {
		t.Fatal("expected safe user ID to be whitelisted")
	}
	if isAutoDisableWhitelisted(userRiskMaxWhitelistUserID+1, whitelist) {
		t.Fatal("unsafe user ID must not be whitelisted")
	}
}

func TestAutoDisableWhitelistDefaultsAndJSONRoundTrip(t *testing.T) {
	for _, raw := range []string{"", `{}`, `{"auto_disable_enabled":true}`, `{"auto_disable_whitelist_user_ids":null}`} {
		config := ParseUserRiskConfig(raw)
		if config.AutoDisableWhitelistUserIDs == nil || len(config.AutoDisableWhitelistUserIDs) != 0 {
			t.Fatalf("legacy policy %q did not return an empty whitelist array: %#v", raw, config)
		}
		body, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		if got := ParseUserRiskConfig(string(body)); !reflect.DeepEqual(got, config) {
			t.Fatalf("whitelist JSON roundtrip changed policy: got=%#v want=%#v", got, config)
		}
	}
}

func TestAutoDisableWhitelistInvalidPersistedPoliciesStopAutomation(t *testing.T) {
	for _, raw := range []string{
		`{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":"42"}`,
		`{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":[1.5]}`,
		`{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":["42"]}`,
		`{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":[null]}`,
	} {
		if got := ParseUserRiskConfig(raw); got.AutoDisableEnabled {
			t.Errorf("invalid persisted policy enabled automatic disabling: %s", raw)
		}
	}
	config := DefaultUserRiskConfig()
	config.AutoDisableEnabled = true
	for i := 1; i <= userRiskMaxAutoDisableWhitelist+1; i++ {
		config.AutoDisableWhitelistUserIDs = append(config.AutoDisableWhitelistUserIDs, int64(i))
	}
	body, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	got := ParseUserRiskConfig(string(body))
	if got.AutoDisableEnabled || !reflect.DeepEqual(got.AutoDisableWhitelistUserIDs, config.AutoDisableWhitelistUserIDs) {
		t.Fatal("oversized persisted whitelist must stop automation without dropping protected IDs")
	}
}

func TestAutoDisableWhitelistExecutionGuards(t *testing.T) {
	users := []remoteUser{{ID: 42, Role: "user", Status: "active", Email: "fixture.a1234@gmail.com"}}
	config := DefaultUserRiskConfig()
	config.AutoDisableEnabled = true
	config.SuspiciousEmailWeight = 80
	service := &Service{} // Any credential, network, or database access is a test failure.
	station := &storage.RelayStation{ID: 1}
	disabled := config
	disabled.Enabled = false
	if err := service.autoDisableRiskUsers(context.Background(), 1, station, users, disabled, true); err != nil {
		t.Fatal(err)
	}
	disabled = config
	disabled.AutoDisableEnabled = false
	if err := service.autoDisableRiskUsers(context.Background(), 1, station, users, disabled, true); err != nil {
		t.Fatal(err)
	}
	if err := service.autoDisableRiskUsers(context.Background(), 1, station, users, config, false); !errors.Is(err, errRiskDataIncomplete) {
		t.Fatalf("incomplete risk data error = %v", err)
	}
	config.AutoDisableWhitelistUserIDs = []int64{0, 42}
	if err := service.autoDisableRiskUsers(context.Background(), 1, station, users, config, true); err == nil {
		t.Fatal("invalid whitelist must stop the entire batch before credential access")
	}
}
