package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
)

const accountCopySecret = "fixture-copy-full-secret-do-not-leak"

func accountCopyResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func accountCopyEnvelope(t *testing.T, data any) *http.Response {
	t.Helper()
	body, err := json.Marshal(map[string]any{"code": 0, "data": data})
	if err != nil {
		t.Fatal(err)
	}
	return accountCopyResponse(200, string(body))
}

func accountCopyStationStep(t *testing.T, stationIDs ...uint) (*crypto.Cipher, degradationRunSQLStep) {
	t.Helper()
	cipher, err := crypto.NewCipher("offline-account-copy-test")
	if err != nil {
		t.Fatal(err)
	}
	rows := make([][]driver.Value, 0, len(stationIDs))
	for _, id := range stationIDs {
		key, encryptErr := cipher.Encrypt(fmt.Sprintf("station-%d-private-key", id))
		if encryptErr != nil {
			t.Fatal(encryptErr)
		}
		rows = append(rows, []driver.Value{int64(id), fmt.Sprintf("station-%d", id), fmt.Sprintf("https://station-%d.test", id), key})
	}
	return cipher, degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "name", "base_url", "api_key_cipher"}, rows: rows}
}

func accountCopySourceStep(accountType string) degradationRunSQLStep {
	return degradationRunSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"external_id", "name", "type"}, rows: [][]driver.Value{{int64(11), "source-account", accountType}}}
}

func accountCopyExport(t *testing.T, overrides map[string]any) *http.Response {
	t.Helper()
	account := map[string]any{
		"name": "source-account", "platform": "openai", "type": "apikey", "notes": "portable notes", "concurrency": 4, "priority": 8,
		"rate_multiplier": 0.75, "expires_at": int64(1900000000), "auto_pause_on_expired": false,
		"group_ids": []int{9}, "proxy_id": 44, "proxy_key": "source-proxy", "id": 11,
		"credentials": map[string]any{"api_key": accountCopySecret, "base_url": "https://provider.test/v1", "model_mapping": map[string]string{"alias": "model"}, "account_id": "provider-account-id", "provider_account": map[string]any{"id": "provider-id", "account_id": "nested-provider-account-id", "private_key": accountCopySecret}, "huge_value": json.RawMessage("9007199254740993123"), "proxy_id": 44, "group_mapping": map[string]int{"default": 9}},
		"extra":       map[string]any{"quota_daily_limit": 100, "quota_daily_used": 15, "quota_daily_reset_at": "private-runtime", "upstream_billing_group_sync_enabled": true, "upstream_billing_probe_enabled": true, "group_ids": []int{9}, "crs_account_id": 20, "session_id_masking_enabled": true, "custom_headers": map[string]string{"X-Test": "portable"}, "nested": []any{map[string]any{"proxy_id": 44, "group_id": 9, "model": "portable"}}},
	}
	for key, value := range overrides {
		account[key] = value
	}
	return accountCopyEnvelope(t, map[string]any{"type": "sub2api-data", "version": 1, "proxies": []any{}, "accounts": []any{account}})
}

func accountCopyDetail(t *testing.T) *http.Response {
	return accountCopyEnvelope(t, map[string]any{"id": 11, "name": "source-account", "platform": "openai", "type": "apikey", "credentials": map[string]any{"api_key": "sk-***"}})
}

func accountCopySnapshotSteps(t *testing.T) []degradationRunSQLStep {
	t.Helper()
	return []degradationRunSQLStep{
		{contains: `FROM "relay_accounts"`, columns: []string{"id", "external_id", "model_type", "user_charge_excluded"}, rows: [][]driver.Value{{int64(502), int64(202), "gpt", true}}},
		{contains: `FROM "relay_groups"`, columns: []string{"id", "external_id"}, rows: [][]driver.Value{{int64(903), int64(703)}}},
		{contains: `DELETE FROM "relay_account_groups"`},
		{contains: `DELETE FROM "relay_accounts"`},
		{contains: `INSERT INTO "relay_accounts"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(502)}, {int64(503)}}, check: func(_ context.Context, query string, args []driver.NamedValue) {
			parts := strings.Split(query, "DO UPDATE SET")
			if len(parts) != 2 || strings.Contains(parts[1], `"model_type"=`) || strings.Contains(parts[1], `"user_charge_excluded"=`) {
				t.Errorf("snapshot would overwrite operator-owned settings")
			}
			for _, arg := range args {
				if strings.Contains(fmt.Sprint(arg.Value), accountCopySecret) {
					t.Error("credential reached SQL")
				}
			}
		}},
		{contains: `INSERT INTO "relay_account_groups"`, check: func(_ context.Context, _ string, args []driver.NamedValue) {
			if len(args) != 2 || args[0].Value != int64(502) || args[1].Value != int64(903) {
				t.Errorf("snapshot joins did not come solely from target: %+v", args)
			}
		}},
	}
}

func TestAccountCopySuccessPreservesPortableConfigurationWithoutBindings(t *testing.T) {
	cipher, station := accountCopyStationStep(t, 1, 2)
	sourceRecheck, targetRecheck := station, station
	sourceRecheck.rows = station.rows[:1]
	targetRecheck.rows = station.rows[1:2]
	steps := append([]degradationRunSQLStep{station, accountCopySourceStep("apikey"), sourceRecheck, targetRecheck, targetRecheck}, accountCopySnapshotSteps(t)...)
	repo, state := newDegradationRunSQL(t, steps...)
	posts, gets := 0, 0
	svc := &Service{stations: repo, cipher: cipher, client: &http.Client{Transport: degradationTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("x-api-key") != strings.TrimSuffix(req.URL.Host, ".test")+"-private-key" {
			t.Errorf("wrong station-specific credential")
		}
		switch req.URL.Host + req.URL.Path {
		case "station-1.test/api/v1/admin/accounts/11":
			gets++
			return accountCopyDetail(t), nil
		case "station-1.test/api/v1/admin/accounts/data":
			gets++
			if req.URL.Query().Get("ids") != "11" || req.URL.Query().Get("include_proxies") != "false" {
				t.Error("export must be scoped to exactly one account and exclude proxies")
			}
			return accountCopyExport(t, nil), nil
		case "station-2.test/api/v1/admin/accounts/data":
			posts++
			if req.Method != http.MethodPost || req.GetBody != nil || req.Header.Get("Idempotency-Key") != "" {
				t.Error("import could replay")
			}
			body, _ := io.ReadAll(req.Body)
			var payload struct {
				Data struct {
					Accounts []map[string]json.RawMessage `json:"accounts"`
					Proxies  []any                        `json:"proxies"`
				} `json:"data"`
				Skip bool `json:"skip_default_group_bind"`
			}
			if json.Unmarshal(body, &payload) != nil || !payload.Skip || len(payload.Data.Accounts) != 1 || len(payload.Data.Proxies) != 0 {
				t.Fatal("import must explicitly skip default groups and exclude proxies")
			}
			account := payload.Data.Accounts[0]
			for _, key := range []string{"id", "group_ids", "proxy_id", "proxy_key"} {
				if _, ok := account[key]; ok {
					t.Errorf("nonportable field %s in payload", key)
				}
			}
			var creds, extra map[string]json.RawMessage
			_ = json.Unmarshal(account["credentials"], &creds)
			_ = json.Unmarshal(account["extra"], &extra)
			if string(creds["api_key"]) != `"`+accountCopySecret+`"` || string(creds["account_id"]) != `"provider-account-id"` || string(creds["huge_value"]) != "9007199254740993123" || !strings.Contains(string(creds["provider_account"]), `"id":"provider-id"`) || !strings.Contains(string(creds["provider_account"]), `"account_id":"nested-provider-account-id"`) {
				t.Error("complete credentials or exact numeric values were lost")
			}
			if string(extra["quota_daily_limit"]) != "100" || string(extra["upstream_billing_probe_enabled"]) != "true" || len(extra["quota_daily_used"]) != 0 || len(extra["upstream_billing_group_sync_enabled"]) != 0 {
				t.Error("portable configuration/transient state selection is wrong")
			}
			for _, token := range []string{`"group_ids"`, `"group_id"`, `"group_mapping"`, `"proxy_id"`, `"proxy_key"`, `"crs_account_id"`} {
				if strings.Contains(string(body), token) {
					t.Errorf("local reference %s leaked into import", token)
				}
			}
			if string(account["concurrency"]) != "4" || string(account["priority"]) != "8" || string(account["rate_multiplier"]) != "0.75" || string(account["auto_pause_on_expired"]) != "false" {
				t.Error("portable top-level configuration lost")
			}
			return accountCopyEnvelope(t, map[string]any{"account_created": 1, "account_failed": 0}), nil
		case "station-2.test/api/v1/admin/accounts":
			gets++
			return accountCopyEnvelope(t, map[string]any{"page": 1, "pages": 1, "total": 2, "items": []any{map[string]any{"id": 202, "name": "existing-target", "type": "apikey", "group_ids": []int{703}}, map[string]any{"id": 203, "name": "source-account", "type": "apikey", "group_ids": []int{}}}}), nil
		default:
			t.Fatalf("unexpected fixture request %s %s", req.Method, req.URL)
			return nil, errors.New("fixture denied")
		}
	})}}
	result, err := svc.CopyAccounts(context.Background(), 1, CopyAccountsInput{AccountIDs: []int64{11}, TargetStationIDs: []uint{2}})
	if err != nil || result.Requested != 1 || result.Succeeded != 1 || result.Failed != 0 || len(result.SyncErrors) != 0 || posts != 1 || gets != 3 || state.commits != 1 {
		t.Fatalf("copy failed: result=%+v err=%v calls=%d/%d commits=%d", result, err, posts, gets, state.commits)
	}
	if len(result.Results) != 1 || !result.Results[0].Success || result.Results[0].ExternalID != nil || result.Results[0].SourceAccountExternalID != 11 || result.Results[0].TargetStationID != 2 {
		t.Fatalf("wrong result: %+v", result)
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), accountCopySecret) {
		t.Error("credential escaped in result")
	}
}

// Sub2API registers GET /accounts/data for export and POST /accounts/data for
// import in both deployed versions (0.2.4 and 0.2.17). Keep a real HTTP server
// with only that route: a transport mock accepting an invented /accounts/import
// path previously let every test pass while every real import failed.
func TestAccountCopyImportUsesSub2APIDataRoute(t *testing.T) {
	calls, imports := 0, 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		if req.Method != http.MethodPost || req.URL.Path != "/api/v1/admin/accounts/data" {
			http.NotFound(w, req)
			return
		}
		imports++
		if req.Header.Get("x-api-key") != accountCopySecret || req.Header.Get("Content-Type") != "application/json" {
			t.Error("import authentication or content type missing")
		}
		var payload struct {
			Data                 copyAccountPayload `json:"data"`
			SkipDefaultGroupBind bool               `json:"skip_default_group_bind"`
		}
		if json.NewDecoder(req.Body).Decode(&payload) != nil || !payload.SkipDefaultGroupBind || payload.Data.Proxies == nil || len(payload.Data.Proxies) != 0 || len(payload.Data.Accounts) != 1 {
			t.Error("import does not match the Sub2API data contract")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		account := payload.Data.Accounts[0]
		if payload.Data.Type != "sub2api-data" || payload.Data.Version != 1 || account.Name != "route-fixture" || string(account.Credentials["api_key"]) != `"`+accountCopySecret+`"` {
			t.Error("portable account data missing")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"proxy_created":0,"proxy_reused":0,"proxy_failed":0,"account_created":1,"account_failed":0,"errors":[]}}`)
	}))
	defer upstream.Close()
	svc := &Service{client: upstream.Client()}
	account := copyAccountData{Name: "route-fixture", Platform: "openai", Type: "apikey", Credentials: map[string]json.RawMessage{"api_key": json.RawMessage(`"` + accountCopySecret + `"`)}, Concurrency: 1}
	if err := svc.importCopyAccount(context.Background(), copyStation{baseURL: upstream.URL, apiKey: accountCopySecret}, account); err != nil {
		t.Fatalf("documented Sub2API import route failed: %v; requests=%d imports=%d", err, calls, imports)
	}
	if calls != 1 || imports != 1 {
		t.Fatalf("import must execute once: requests=%d imports=%d", calls, imports)
	}
}

func TestAccountCopyPartialFailureAndRefreshFailuresAreVisibleAndSanitized(t *testing.T) {
	cipher, station := accountCopyStationStep(t, 1, 2, 3)
	sourceRecheck, targetTwo, targetThree := station, station, station
	sourceRecheck.rows = station.rows[:1]
	targetTwo.rows = station.rows[1:2]
	targetThree.rows = station.rows[2:3]
	repo, _ := newDegradationRunSQL(t, station, accountCopySourceStep("apikey"), sourceRecheck, targetTwo, targetThree, targetTwo, targetThree)
	posts, refreshes := map[string]int{}, map[string]int{}
	svc := &Service{stations: repo, cipher: cipher, client: &http.Client{Transport: degradationTestTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/v1/admin/accounts/11":
			return accountCopyDetail(t), nil
		case "/api/v1/admin/accounts/data":
			if req.Method == http.MethodGet {
				return accountCopyExport(t, nil), nil
			}
			if req.Method != http.MethodPost {
				t.Fatalf("unexpected data method %s", req.Method)
			}
			posts[req.URL.Host]++
			if req.URL.Host == "station-2.test" {
				return accountCopyEnvelope(t, map[string]any{"account_created": 1}), nil
			}
			return accountCopyResponse(400, `{"message":"`+accountCopySecret+`"}`), nil
		case "/api/v1/admin/accounts":
			refreshes[req.URL.Host]++
			return nil, errors.New(accountCopySecret)
		default:
			t.Fatal("unexpected request")
			return nil, errors.New("fixture")
		}
	})}}
	var logs strings.Builder
	oldWriter := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(oldWriter)
	result, err := svc.CopyAccounts(context.Background(), 1, CopyAccountsInput{AccountIDs: []int64{11}, TargetStationIDs: []uint{2, 3}})
	if err != nil || result.Requested != 2 || result.Succeeded != 1 || result.Failed != 1 || len(result.SyncErrors) != 2 || len(result.Results) != 2 {
		t.Fatalf("partial result=%+v err=%v", result, err)
	}
	if !reflect.DeepEqual(posts, map[string]int{"station-2.test": 1, "station-3.test": 1}) || !reflect.DeepEqual(refreshes, posts) {
		t.Fatalf("imports must happen once; all attempted targets refresh: %v %v", posts, refreshes)
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), accountCopySecret) || strings.Contains(logs.String(), accountCopySecret) || strings.Contains(string(encoded), "station-3.test") {
		t.Error("private upstream error exposed")
	}
}

func TestAccountCopyValidateRejectsInvalidAndOversizedBatches(t *testing.T) {
	good := CopyAccountsInput{AccountIDs: []int64{11}, TargetStationIDs: []uint{2}}
	manyAccounts, manyTargets := make([]int64, 101), make([]uint, 11)
	for i := range manyAccounts {
		manyAccounts[i] = int64(i + 1)
	}
	for i := range manyTargets {
		manyTargets[i] = uint(i + 2)
	}
	for _, in := range []CopyAccountsInput{{}, {AccountIDs: []int64{11}}, {TargetStationIDs: []uint{2}}, {AccountIDs: []int64{0}, TargetStationIDs: []uint{2}}, {AccountIDs: []int64{-1}, TargetStationIDs: []uint{2}}, {AccountIDs: []int64{11, 11}, TargetStationIDs: []uint{2}}, {AccountIDs: []int64{11}, TargetStationIDs: []uint{1}}, {AccountIDs: []int64{11}, TargetStationIDs: []uint{0}}, {AccountIDs: []int64{11}, TargetStationIDs: []uint{2, 2}}, {AccountIDs: manyAccounts, TargetStationIDs: []uint{2}}, {AccountIDs: []int64{11}, TargetStationIDs: manyTargets}, {AccountIDs: manyAccounts[:100], TargetStationIDs: manyTargets[:4]}} {
		if !errors.Is(in.Validate(1), ErrInvalidCopyAccountsInput) {
			t.Errorf("accepted invalid batch %+v", in)
		}
		var svc *Service
		if _, err := svc.CopyAccounts(context.Background(), 1, in); !errors.Is(err, ErrInvalidCopyAccountsInput) {
			t.Errorf("invalid batch reached dependencies: %v", err)
		}
	}
	if good.Validate(1) != nil || good.Validate(0) == nil {
		t.Fatal("station validation wrong")
	}
}

func TestAccountCopyRequiresAllManagedStationsAndSourceMembershipBeforeHTTP(t *testing.T) {
	for _, mode := range []string{"missing target", "unmanaged target", "invalid cipher", "missing source", "database failure"} {
		t.Run(mode, func(t *testing.T) {
			cipher, station := accountCopyStationStep(t, 1, 2)
			steps := []degradationRunSQLStep{station}
			want := ErrInvalidCopyAccountsInput
			switch mode {
			case "missing target":
				station.rows = station.rows[:1]
			case "unmanaged target":
				station.rows[1][3] = ""
			case "invalid cipher":
				station.rows[1][3] = accountCopySecret
				want = ErrAccountCopyUnavailable
			case "missing source":
				steps = append(steps, degradationRunSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"external_id"}})
			case "database failure":
				station.err = errors.New(accountCopySecret)
				want = ErrAccountCopyUnavailable
			}
			steps[0] = station
			repo, _ := newDegradationRunSQL(t, steps...)
			svc := &Service{stations: repo, cipher: cipher, client: &http.Client{Transport: degradationTestTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("invalid batch reached HTTP")
				return nil, errors.New("fixture")
			})}}
			_, err := svc.CopyAccounts(context.Background(), 1, CopyAccountsInput{AccountIDs: []int64{11}, TargetStationIDs: []uint{2}})
			if !errors.Is(err, want) || strings.Contains(err.Error(), accountCopySecret) {
				t.Fatalf("got %v want %v", err, want)
			}
		})
	}
}

func TestAccountCopyRejectsOAuthAndUnsafeExportsWithoutImport(t *testing.T) {
	for _, mode := range []string{"oauth", "changed type", "shadow", "wrong detail ID", "wrong export", "redacted key", "missing key"} {
		t.Run(mode, func(t *testing.T) {
			cipher, station := accountCopyStationStep(t, 1, 2)
			typ := "apikey"
			if mode == "oauth" {
				typ = "oauth"
			}
			steps := []degradationRunSQLStep{station, accountCopySourceStep(typ)}
			if mode != "oauth" {
				sourceRecheck := station
				sourceRecheck.rows = station.rows[:1]
				steps = append(steps, sourceRecheck)
			}
			repo, _ := newDegradationRunSQL(t, steps...)
			svc := &Service{stations: repo, cipher: cipher, client: &http.Client{Transport: degradationTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatal("unsupported account was imported")
				}
				if req.URL.Path == "/api/v1/admin/accounts/11" {
					detail := map[string]any{"id": 11, "name": "source-account", "platform": "openai", "type": "apikey"}
					if mode == "changed type" {
						detail["type"] = "oauth"
					}
					if mode == "shadow" {
						detail["parent_account_id"] = 99
					}
					if mode == "wrong detail ID" {
						detail["id"] = 12
					}
					return accountCopyEnvelope(t, detail), nil
				}
				if req.URL.Path != "/api/v1/admin/accounts/data" {
					t.Fatal("unexpected request")
				}
				overrides := map[string]any{}
				if mode == "wrong export" {
					overrides["name"] = "other"
				}
				if mode == "redacted key" {
					overrides["credentials"] = map[string]string{"api_key": "sk-***"}
				}
				if mode == "missing key" {
					overrides["credentials"] = map[string]string{"base_url": "https://provider.test"}
				}
				return accountCopyExport(t, overrides), nil
			})}}
			result, err := svc.CopyAccounts(context.Background(), 1, CopyAccountsInput{AccountIDs: []int64{11}, TargetStationIDs: []uint{2}})
			if err != nil || result.Failed != 1 || result.Succeeded != 0 || result.Results[0].Error == "" || len(result.SyncErrors) != 0 {
				t.Fatalf("unsafe account result=%+v err=%v", result, err)
			}
		})
	}
}

func TestAccountCopyHTTPRejectsRedirectsAndNeverReplaysPOST(t *testing.T) {
	for _, location := range []string{"https://other.test/capture", "https://station-2.test/capture"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(method+location, func(t *testing.T) {
				calls := 0
				svc := &Service{client: &http.Client{Transport: degradationTestTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls != 1 {
						t.Fatal("followed redirect")
					}
					if req.GetBody != nil {
						t.Error("request can replay")
					}
					response := accountCopyResponse(http.StatusTemporaryRedirect, accountCopySecret)
					response.Header.Set("Location", location)
					return response, nil
				})}}
				var output map[string]any
				err := svc.accountCopyJSON(context.Background(), copyStation{baseURL: "https://station-2.test", apiKey: accountCopySecret}, method, "/import", map[string]string{"key": accountCopySecret}, &output)
				if err == nil || strings.Contains(err.Error(), accountCopySecret) || calls != 1 {
					t.Fatalf("redirect accepted or exposed: %v calls=%d", err, calls)
				}
			})
		}
	}
	calls := 0
	svc := &Service{client: &http.Client{Transport: degradationTestTransport(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New(accountCopySecret) })}}
	if err := svc.importCopyAccount(context.Background(), copyStation{baseURL: "https://station-2.test", apiKey: accountCopySecret}, copyAccountData{}); err == nil || calls != 1 || strings.Contains(err.Error(), accountCopySecret) {
		t.Fatalf("network POST result: calls=%d err=%v", calls, err)
	}
}

func TestAccountCopyRechecksStationBeforeEachRemoteOperation(t *testing.T) {
	for _, operation := range []string{"export", "import", "refresh"} {
		for _, change := range []string{"source", "credential", "unsynced mirror"} {
			t.Run(operation+"/"+change, func(t *testing.T) {
				cipher, current := accountCopyStationStep(t, 2)
				captured := copyStation{
					station: storage.RelayStation{ID: 2, BaseURL: "https://station-2.test", APIKeyCipher: current.rows[0][3].(string)},
					baseURL: "https://station-2.test", apiKey: "station-2-private-key",
				}
				switch change {
				case "source":
					current.rows[0][2] = "https://changed-station.test"
				case "credential":
					rotated, err := cipher.Encrypt("rotated-fixture-key")
					if err != nil {
						t.Fatal(err)
					}
					current.rows[0][3] = rotated
				case "unsynced mirror":
					current.columns = append(current.columns, "financial_source_key")
					current.rows[0] = append(current.rows[0], accountFinancialSourceKey("https://previous-station.test"))
				}
				repo, _ := newDegradationRunSQL(t, current)
				httpCalls := 0
				svc := &Service{stations: repo, cipher: cipher, client: &http.Client{Transport: degradationTestTransport(func(*http.Request) (*http.Response, error) {
					httpCalls++
					return nil, errors.New("offline fixture forbids HTTP after station change")
				})}}
				// Intentionally leave financial history disabled: source and key
				// validation must also protect callers without a history store.
				var err error
				switch operation {
				case "export":
					_, err = svc.exportCopyAccount(context.Background(), captured, storage.RelayAccount{ExternalID: 11, Type: "apikey"})
				case "import":
					err = svc.importCopyTargetAccount(context.Background(), captured, copyAccountData{})
				case "refresh":
					err = svc.syncAccountCopyTarget(context.Background(), captured)
				}
				if !errors.Is(err, ErrAccountCopyUnavailable) || httpCalls != 0 {
					t.Fatalf("changed station reached HTTP or escaped validation: err=%v calls=%d", err, httpCalls)
				}
			})
		}
	}
}

func TestAccountCopyInvalidSnapshotDoesNotDeleteLocalInventory(t *testing.T) {
	for _, data := range []any{map[string]any{}, map[string]any{"items": nil}, map[string]any{"page": 2, "items": []any{}}, map[string]any{"page": 1, "pages": 1, "total": 2, "items": []any{map[string]int{"id": 1}}}, map[string]any{"page": 1, "pages": 1, "items": []any{map[string]int{"id": 1}, map[string]int{"id": 1}}}, map[string]any{"page": 1, "total": 4, "items": []any{}}} {
		t.Run(fmt.Sprint(data), func(t *testing.T) {
			_, station := accountCopyStationStep(t, 2)
			repo, _ := newDegradationRunSQL(t, station)
			svc := &Service{stations: repo, client: &http.Client{Transport: degradationTestTransport(func(*http.Request) (*http.Response, error) { return accountCopyEnvelope(t, data), nil })}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			target := copyStation{station: storage.RelayStation{ID: 2, APIKeyCipher: station.rows[0][3].(string)}, baseURL: "https://station-2.test"}
			if svc.syncAccountCopyTarget(ctx, target) == nil {
				t.Fatal("invalid snapshot was persisted")
			}
		})
	}
}
