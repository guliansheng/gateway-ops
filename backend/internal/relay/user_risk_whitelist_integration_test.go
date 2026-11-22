package relay

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/crypto"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// This local wrapper reuses the shared SQL script but lets CAS tests simulate
// a conditional UPDATE affecting zero rows. Other fixtures keep their behavior.
type userRiskWhitelistCASConnector struct {
	degradationRunConnector
	rowsAffected int64
}

type userRiskWhitelistCASConn struct {
	*degradationRunConn
	rowsAffected int64
}

func (c userRiskWhitelistCASConnector) Connect(context.Context) (driver.Conn, error) {
	return &userRiskWhitelistCASConn{
		degradationRunConn: &degradationRunConn{state: c.state},
		rowsAffected:       c.rowsAffected,
	}, nil
}

func (c *userRiskWhitelistCASConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	step := c.step(ctx, query, args)
	return driver.RowsAffected(c.rowsAffected), step.err
}

func newUserRiskWhitelistCASRepo(t *testing.T, rowsAffected int64, steps ...degradationRunSQLStep) *storage.RelayStations {
	t.Helper()
	state := &degradationRunSQL{t: t, steps: steps}
	sqlDB := sql.OpenDB(userRiskWhitelistCASConnector{
		degradationRunConnector: degradationRunConnector{state: state},
		rowsAffected:            rowsAffected,
	})
	t.Cleanup(func() {
		_ = sqlDB.Close()
		if len(state.steps) != 0 {
			t.Errorf("%d whitelist CAS SQL steps not consumed", len(state.steps))
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		DisableAutomaticPing:   true,
		SkipDefaultTransaction: true,
		Logger:                 logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	return storage.NewRelayStations(db)
}

// The existing scripted connector and this in-memory transport reject all
// unexpected SQL and HTTP requests. No socket, database, or real user is used.
func userRiskWhitelistFixture(t *testing.T, steps []degradationRunSQLStep, handler func(*http.Request) (int, string)) (*Service, string) {
	t.Helper()
	cipher, err := crypto.NewCipher("offline-user-risk-whitelist-cipher")
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := cipher.Encrypt("fixture-user-risk-admin-key")
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := newDegradationRunSQL(t, steps...)
	client := &http.Client{Transport: degradationTestTransport(func(r *http.Request) (*http.Response, error) {
		status, body := handler(r)
		return &http.Response{
			StatusCode: status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
	return &Service{stations: repo, cipher: cipher, client: client}, ciphertext
}

func userRiskWhitelistStationRead(t *testing.T, stationID uint, raw string) degradationRunSQLStep {
	t.Helper()
	return degradationRunSQLStep{
		contains: `FROM "relay_stations"`,
		columns:  []string{"id", "user_risk_config_json"},
		rows:     [][]driver.Value{{int64(stationID), raw}},
		check: func(_ context.Context, query string, args []driver.NamedValue) {
			if len(args) == 0 || args[0].Value != int64(stationID) {
				t.Fatalf("risk configuration read used wrong station: SQL=%s args=%+v", query, args)
			}
		},
	}
}

func userRiskWhitelistLogInsert(t *testing.T, stationID uint, user remoteUser, actionScore, threshold int, beforeInsert func()) degradationRunSQLStep {
	t.Helper()
	return degradationRunSQLStep{
		contains: `INSERT INTO "relay_user_auto_disable_logs"`,
		columns:  []string{"id"},
		rows:     [][]driver.Value{{int64(101)}},
		check: func(_ context.Context, _ string, args []driver.NamedValue) {
			if beforeInsert != nil {
				beforeInsert()
			}
			if len(args) != 10 {
				t.Fatalf("auto-disable log arguments = %+v, want ten model fields including association evidence", args)
			}
			want := []any{int64(stationID), user.ID, user.Email, user.Username, int64(actionScore), int64(threshold)}
			for i, value := range want {
				if args[i].Value != value {
					t.Errorf("auto-disable log field %d = %v, want %v", i, args[i].Value, value)
				}
			}
			raw, ok := args[6].Value.(string)
			if !ok {
				t.Fatalf("risk-reason snapshot is not JSON text: %T", args[6].Value)
			}
			var details []UserRiskReason
			if err := json.Unmarshal([]byte(raw), &details); err != nil || len(details) != 1 {
				t.Fatalf("saved reason snapshot = %#v, want one action reason (decode error: %v)", details, err)
			}
			reason := details[0]
			if reason.Key != "suspicious_email" || reason.Label != "邮箱格式规则命中" || reason.Score != actionScore || reason.BaseScore != actionScore || reason.Observed != 1 || reason.Threshold != 1 || reason.RegistrationIP != "" || len(reason.RelatedUserIDs) != 0 {
				t.Fatalf("saved reason = %+v, want only the %d-point email format rule", reason, actionScore)
			}
			evidenceRaw, ok := args[7].Value.(string)
			if !ok {
				t.Fatalf("association evidence snapshot is not JSON text: %T", args[7].Value)
			}
			var evidence UserAssociationEvidence
			if err := json.Unmarshal([]byte(evidenceRaw), &evidence); err != nil || !reflect.DeepEqual(evidence, UserAssociationEvidence{Version: 1, Status: "unavailable"}) {
				t.Fatalf("saved association evidence = %q, want a versioned unavailable snapshot (decode error: %v)", evidenceRaw, err)
			}
			for _, i := range []int{8, 9} {
				if at, ok := args[i].Value.(time.Time); !ok || at.IsZero() {
					t.Errorf("auto-disable log timestamp %d = %v, want a nonzero time", i, args[i].Value)
				}
			}
		},
	}
}

func checkUserRiskWhitelistDisableRequest(t *testing.T, r *http.Request, host string, userID int64) {
	t.Helper()
	if want := fmt.Sprintf("/api/v1/admin/users/%d", userID); r.Method != http.MethodPut || r.URL.Host != host || r.URL.Path != want || r.URL.RawQuery != "" {
		t.Fatalf("unexpected user mutation: %s %s", r.Method, r.URL)
	}
	if r.Header.Get("x-api-key") != "fixture-user-risk-admin-key" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatal("automatic disable did not use the fixture admin JSON request")
	}
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(body, map[string]string{"status": "disabled"}) {
		t.Fatalf("automatic disable body = %#v, want only status=disabled", body)
	}
}

func userRiskActionEnvelope(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"code":0,"data":%s}`, raw)
}

func checkUserRiskActionRead(t *testing.T, r *http.Request, host string, userID int64) {
	t.Helper()
	if want := fmt.Sprintf("/api/v1/admin/users/%d", userID); r.Method != http.MethodGet || r.URL.Host != host || r.URL.Path != want || r.URL.RawQuery != "" {
		t.Fatalf("unexpected action target read: %s %s", r.Method, r.URL)
	}
	if r.Header.Get("x-api-key") != "fixture-user-risk-admin-key" || r.Header.Get("Cache-Control") != "no-cache" {
		t.Fatal("action target read did not use the station fixture key and request revalidation")
	}
}

func TestUserRiskWhitelistMixedBatchOnlyDisablesAndLogsEligibleUser(t *testing.T) {
	config := DefaultUserRiskConfig()
	config.AutoDisableEnabled = true
	config.AutoDisableWhitelistUserIDs = []int64{77, 42, 42}
	config.SuspiciousEmailWeight = 80
	users := []remoteUser{
		{ID: 42, Status: "active", Role: "user", Email: "protected.a1234@gmail.com"},
		{ID: 7, Status: "active", Role: "user", Email: "eligible.a1234@gmail.com", Username: "eligible-user"},
		{ID: 8, Status: "active", Role: "user", Email: "below-threshold@example.com"},
		{ID: 9, Status: "active", Role: " AdMiN ", Email: "admin.a1234@gmail.com"},
		{ID: 10, Status: "disabled", Role: "user", Email: "disabled.a1234@gmail.com"},
		{ID: 77, Status: " AcTiVe ", Role: "user", Email: "protected2.a1234@gmail.com"},
	}
	requests, reads, logs := 0, 0, 0
	steps := []degradationRunSQLStep{userRiskWhitelistLogInsert(t, 3, users[1], 80, config.AutoDisableThreshold, func() {
		if reads != 1 || requests != 1 {
			t.Fatalf("successful-disable log inserted before the sole eligible PUT: requests=%d", requests)
		}
		logs++
	})}
	service, ciphertext := userRiskWhitelistFixture(t, steps, func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet {
			checkUserRiskActionRead(t, r, "user-risk-fixture.invalid", 7)
			reads++
			return http.StatusOK, userRiskActionEnvelope(t, users[1])
		}
		requests++
		checkUserRiskWhitelistDisableRequest(t, r, "user-risk-fixture.invalid", 7)
		return http.StatusOK, `{"code":0,"data":{}}`
	})
	station := &storage.RelayStation{ID: 3, BaseURL: "https://user-risk-fixture.invalid", APIKeyCipher: ciphertext}
	if err := service.autoDisableRiskUsers(context.Background(), station.ID, station, users, config, true); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || reads != 1 || logs != 1 {
		t.Fatalf("batch effects = %d PUTs, %d target reads, %d successful-disable logs; want one each", requests, reads, logs)
	}
}

func TestUserRiskWhitelistIsScopedToStation(t *testing.T) {
	protected := DefaultUserRiskConfig()
	protected.AutoDisableEnabled = true
	protected.AutoDisableWhitelistUserIDs = []int64{42}
	protected.SuspiciousEmailWeight = 80
	unprotected := DefaultUserRiskConfig()
	unprotected.AutoDisableEnabled = true
	unprotected.SuspiciousEmailWeight = 80
	protectedJSON, err := json.Marshal(protected)
	if err != nil {
		t.Fatal(err)
	}
	unprotectedJSON, err := json.Marshal(unprotected)
	if err != nil {
		t.Fatal(err)
	}
	user := remoteUser{ID: 42, Status: "active", Role: "user", Email: "fixture.a1234@gmail.com"}
	requests, reads, logs := 0, 0, 0
	steps := []degradationRunSQLStep{
		userRiskWhitelistStationRead(t, 1, string(protectedJSON)),
		userRiskWhitelistStationRead(t, 2, string(unprotectedJSON)),
		userRiskWhitelistLogInsert(t, 2, user, 80, unprotected.AutoDisableThreshold, func() { logs++ }),
	}
	service, ciphertext := userRiskWhitelistFixture(t, steps, func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet {
			checkUserRiskActionRead(t, r, "second-station.invalid", user.ID)
			reads++
			return http.StatusOK, userRiskActionEnvelope(t, user)
		}
		requests++
		checkUserRiskWhitelistDisableRequest(t, r, "second-station.invalid", user.ID)
		return http.StatusOK, `{"code":0,"data":{}}`
	})
	first, err := service.UserRiskConfig(1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.UserRiskConfig(2)
	if err != nil {
		t.Fatal(err)
	}
	users := []remoteUser{user}
	station := &storage.RelayStation{ID: 1, BaseURL: "https://first-station.invalid", APIKeyCipher: ciphertext}
	if err := service.autoDisableRiskUsers(context.Background(), 1, station, users, first, true); err != nil {
		t.Fatal(err)
	}
	if reads != 0 || requests != 0 || logs != 0 {
		t.Fatalf("protected station caused %d HTTP requests and %d logs", requests, logs)
	}
	station = &storage.RelayStation{ID: 2, BaseURL: "https://second-station.invalid", APIKeyCipher: ciphertext}
	if err := service.autoDisableRiskUsers(context.Background(), 2, station, users, second, true); err != nil {
		t.Fatal(err)
	}
	if reads != 1 || requests != 1 || logs != 1 {
		t.Fatalf("whitelist leaked to another station: reads=%d requests=%d logs=%d", reads, requests, logs)
	}
}

func checkUserRiskWhitelistConfigUpdate(t *testing.T, query string, args []driver.NamedValue, stationID uint, expectedRaw *string) string {
	t.Helper()
	if !strings.HasPrefix(query, `UPDATE "relay_stations" SET "user_risk_config_json"=`) || !strings.Contains(query, "id = ") || len(args) < 2 {
		t.Fatalf("save did not update only the selected station configuration: SQL=%s args=%+v", query, args)
	}
	stationArg := len(args) - 1
	if expectedRaw != nil {
		stationArg--
		if stationArg < 1 || !strings.Contains(query, "COALESCE(user_risk_config_json, '') = ") || args[len(args)-1].Value != *expectedRaw {
			t.Fatalf("whitelist-preserving save did not compare the exact prior JSON: SQL=%s args=%+v expectedRaw=%q", query, args, *expectedRaw)
		}
	} else if strings.Contains(query, "COALESCE(user_risk_config_json") {
		t.Fatalf("explicit whitelist replacement unexpectedly used preserve-only CAS: SQL=%s args=%+v", query, args)
	}
	if args[stationArg].Value != int64(stationID) {
		t.Fatalf("configuration save targeted wrong station: SQL=%s args=%+v", query, args)
	}
	persisted, ok := args[0].Value.(string)
	if !ok {
		t.Fatalf("configuration update is not JSON text: %T", args[0].Value)
	}
	return persisted
}

func TestSaveUserRiskConfigWhitelistPreservesOmittedAndNullButClearsExplicitEmpty(t *testing.T) {
	for _, tc := range []struct {
		name      string
		field     string
		want      []int64
		readSaved bool
	}{
		{name: "omitted", want: []int64{7, 42}, readSaved: true},
		{name: "null", field: `,"auto_disable_whitelist_user_ids":null`, want: []int64{7, 42}, readSaved: true},
		{name: "explicit empty", field: `,"auto_disable_whitelist_user_ids":[]`, want: []int64{}},
		{name: "explicit replacement", field: `,"auto_disable_whitelist_user_ids":[99,11,99]`, want: []int64{11, 99}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input UserRiskConfig
			payload := `{"enabled":true,"auto_disable_enabled":true,"auto_disable_threshold":85,"lookback_minutes":20,"registration_ip_weight":29` + tc.field + `}`
			if err := json.Unmarshal([]byte(payload), &input); err != nil {
				t.Fatal(err)
			}
			expected := input.Normalize()
			expected.AutoDisableWhitelistUserIDs = tc.want
			var persisted string
			var expectedRaw *string
			steps := []degradationRunSQLStep{}
			if tc.readSaved {
				// Compare the exact saved bytes, not normalized/remarshaled JSON.
				raw := ` {"auto_disable_enabled":true,"registration_ip_weight":75,"auto_disable_whitelist_user_ids":[42,7,42]} `
				expectedRaw = &raw
				steps = append(steps, userRiskWhitelistStationRead(t, 5, raw))
			}
			steps = append(steps, degradationRunSQLStep{
				contains: `UPDATE "relay_stations"`,
				check: func(_ context.Context, query string, args []driver.NamedValue) {
					persisted = checkUserRiskWhitelistConfigUpdate(t, query, args, 5, expectedRaw)
				},
			})
			repo, _ := newDegradationRunSQL(t, steps...)
			service := &Service{stations: repo}
			saved, err := service.SaveUserRiskConfig(5, input)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(saved, expected) {
				t.Fatalf("returned policy = %#v, want %#v", saved, expected)
			}
			if got := ParseUserRiskConfig(persisted); !reflect.DeepEqual(got, expected) {
				t.Fatalf("persisted policy = %#v, want %#v; JSON=%s", got, expected, persisted)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(persisted), &fields); err != nil {
				t.Fatal(err)
			}
			if raw, ok := fields["auto_disable_whitelist_user_ids"]; !ok || string(raw) == "null" {
				t.Fatalf("whitelist must be explicitly serialized as an array: %s", persisted)
			}
		})
	}
}

func TestSaveUserRiskConfigWhitelistDoesNotEraseSavedIDsOnReadFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		err  error
	}{
		{name: "database read failure", err: errors.New("offline fixture read failure")},
		{name: "malformed saved JSON", raw: `{"auto_disable_whitelist_user_ids":[42}`},
		{name: "wrong saved whitelist type", raw: `{"auto_disable_whitelist_user_ids":"42"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := userRiskWhitelistStationRead(t, 5, tc.raw)
			step.err = tc.err
			repo, _ := newDegradationRunSQL(t, step)
			service := &Service{stations: repo}
			input := DefaultUserRiskConfig()
			input.AutoDisableWhitelistUserIDs = nil
			if _, err := service.SaveUserRiskConfig(5, input); err == nil {
				t.Fatal("nil-whitelist save must stop when the existing protection cannot be read")
			}
			// No UPDATE step is allowed: the connector fails if save overwrites
			// the current policy with a partially read or empty protection list.
		})
	}
}

func TestSaveUserRiskConfigWhitelistCASConflictDoesNotOverwrite(t *testing.T) {
	const priorRaw = `{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":[42]}`
	expectedRaw := priorRaw
	writes := 0
	repo := newUserRiskWhitelistCASRepo(t, 0,
		userRiskWhitelistStationRead(t, 5, priorRaw),
		degradationRunSQLStep{
			contains: `UPDATE "relay_stations"`,
			check: func(_ context.Context, query string, args []driver.NamedValue) {
				writes++
				attempted := checkUserRiskWhitelistConfigUpdate(t, query, args, 5, &expectedRaw)
				if got := ParseUserRiskConfig(attempted).AutoDisableWhitelistUserIDs; !reflect.DeepEqual(got, []int64{42}) {
					t.Fatalf("CAS attempt did not preserve the policy it read: %v", got)
				}
				// Zero rows models another writer adding 99 after SELECT: the
				// exact old JSON guard must not match the newer [42,99] policy.
			},
		},
	)
	service := &Service{stations: repo}
	input := DefaultUserRiskConfig()
	input.AutoDisableWhitelistUserIDs = nil
	saved, err := service.SaveUserRiskConfig(5, input)
	if err == nil || err.Error() != "用户风险配置已被修改，请刷新后重试" {
		t.Fatalf("zero-row CAS result = %v, want the refresh-and-retry conflict", err)
	}
	if !reflect.DeepEqual(saved, UserRiskConfig{}) || writes != 1 {
		t.Fatalf("conflicting save reported success or retried: saved=%#v writes=%d", saved, writes)
	}
	// The script allows no fallback UPDATE or automatic retry. Returning the
	// explicit conflict keeps the newer [42,99] policy intact in the database.
}

func TestSaveUserRiskConfigWhitelistWriteFailureIsNotSuccess(t *testing.T) {
	for _, preserve := range []bool{true, false} {
		t.Run(fmt.Sprintf("preserve=%v", preserve), func(t *testing.T) {
			writeErr := errors.New("offline fixture write failure")
			input := DefaultUserRiskConfig()
			var expectedRaw *string
			steps := []degradationRunSQLStep{}
			if preserve {
				input.AutoDisableWhitelistUserIDs = nil
				raw := `{"auto_disable_whitelist_user_ids":[42]}`
				expectedRaw = &raw
				steps = append(steps, userRiskWhitelistStationRead(t, 5, raw))
			}
			steps = append(steps, degradationRunSQLStep{
				contains: `UPDATE "relay_stations"`,
				err:      writeErr,
				check: func(_ context.Context, query string, args []driver.NamedValue) {
					checkUserRiskWhitelistConfigUpdate(t, query, args, 5, expectedRaw)
				},
			})
			repo := newUserRiskWhitelistCASRepo(t, 1, steps...)
			service := &Service{stations: repo}
			saved, err := service.SaveUserRiskConfig(5, input)
			if !errors.Is(err, writeErr) || !reflect.DeepEqual(saved, UserRiskConfig{}) {
				t.Fatalf("failed write was reported as successful: saved=%#v err=%v", saved, err)
			}
		})
	}
}

func TestSaveUserRiskConfigWhitelistCASAcceptsLegacyNullAndEmpty(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  driver.Value
	}{
		{name: "SQL NULL", raw: nil},
		{name: "empty string", raw: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := userRiskWhitelistStationRead(t, 5, "")
			read.rows[0][1] = tc.raw
			expectedRaw := ""
			var persisted string
			repo := newUserRiskWhitelistCASRepo(t, 1, read, degradationRunSQLStep{
				contains: `UPDATE "relay_stations"`,
				check: func(_ context.Context, query string, args []driver.NamedValue) {
					persisted = checkUserRiskWhitelistConfigUpdate(t, query, args, 5, &expectedRaw)
				},
			})
			service := &Service{stations: repo}
			input := DefaultUserRiskConfig()
			input.AutoDisableThreshold = 85
			input.AutoDisableWhitelistUserIDs = nil
			expected := input.Normalize()
			saved, err := service.SaveUserRiskConfig(5, input)
			if err != nil || !reflect.DeepEqual(saved, expected) {
				t.Fatalf("legacy empty policy save = %#v, err=%v; want %#v", saved, err, expected)
			}
			if got := ParseUserRiskConfig(persisted); !reflect.DeepEqual(got, expected) {
				t.Fatalf("legacy empty policy persisted %#v, want %#v", got, expected)
			}
			if !strings.Contains(persisted, `"auto_disable_whitelist_user_ids":[]`) {
				t.Fatalf("legacy empty whitelist was not stored as an explicit array: %s", persisted)
			}
		})
	}
}
