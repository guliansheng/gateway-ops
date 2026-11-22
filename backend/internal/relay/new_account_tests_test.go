package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func autoCacheClaimSteps() []degradationRunSQLStep {
	return []degradationRunSQLStep{
		{contains: `UPDATE "account_cache_tasks"`},
		{contains: `FROM "account_cache_tasks"`, columns: []string{"id", "station_id", "account_external_id", "account_platform", "model", "protocol", "status"}, rows: [][]driver.Value{{int64(5), int64(1), int64(11), "openai", "candidate", "chat", "pending"}}},
		{contains: `UPDATE "account_cache_tasks"`},
	}
}
func autoCacheAllowedSteps(enabled bool, platform string) []degradationRunSQLStep {
	steps := []degradationRunSQLStep{
		{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{contains: `FROM "new_account_tests_settings"`, columns: []string{"cache_enabled", "cache_json"}, rows: [][]driver.Value{{enabled, `{"model":"candidate","protocol":"auto"}`}}},
	}
	if enabled {
		steps = append(steps, degradationRunSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"external_id", "type", "platform"}, rows: [][]driver.Value{{int64(11), "apikey", platform}}})
	}
	return steps
}
func TestAutomaticCacheOutcomeOnlyKnownNoRequestBusyMayRetry(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{{ErrAccountCacheProbeBusy, "pending"}, {fmt.Errorf("wrap: %w", ErrAccountCacheProbeBusy), "pending"}, {ErrAccountCacheUnsupportedAccount, "skipped"}, {context.DeadlineExceeded, "failed"}, {errors.New("fixture-private-credential"), "failed"}} {
		status, reason, raw := automaticCacheOutcome(AccountCacheProbeResult{}, tc.err)
		if status != tc.want || raw != "" || strings.Contains(reason, "fixture-private-credential") {
			t.Fatalf("%s %s %s", status, reason, raw)
		}
	}
}
func TestNewAccountCacheWorkerBusyReturnsPendingWithoutAnyProviderRequest(t *testing.T) {
	requests := 0
	s := newAccountCacheIntegrationService(t, 0, func(*http.Request) (int, string) {
		requests++
		t.Fatal("busy worker sent a provider request")
		return 500, "{}"
	})
	steps := autoCacheClaimSteps()
	steps = append(steps, autoCacheAllowedSteps(true, "openai")...)
	steps = append(steps, degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}, check: func(_ context.Context, q string, _ []driver.NamedValue) {
		if !strings.Contains(q, "FOR UPDATE") {
			t.Fatal(q)
		}
	}})
	steps = append(steps, autoCacheAllowedSteps(true, "openai")...)
	steps = append(steps, degradationRunSQLStep{contains: `UPDATE "account_cache_tasks"`, check: func(_ context.Context, _ string, args []driver.NamedValue) {
		pending := false
		for _, a := range args {
			pending = pending || a.Value == "pending"
		}
		if !pending {
			t.Fatal(args)
		}
	}})
	s.stations, _ = newDegradationRunSQL(t, steps...)
	for i := range s.manualDegradationSlots {
		s.manualDegradationSlots[i].Lock()
		defer s.manualDegradationSlots[i].Unlock()
	}
	if err := s.RunDueNewAccountCacheTests(context.Background()); err != nil || requests != 0 {
		t.Fatalf("requests=%d err=%v", requests, err)
	}
}
func TestNewAccountCacheWorkerUnsupportedAndDisabledNeverCallProvider(t *testing.T) {
	for _, tc := range []struct {
		name, platform string
		enabled        bool
	}{{"unsupported", "gemini", true}, {"closed", "openai", false}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAccountCacheIntegrationService(t, 0, func(*http.Request) (int, string) { t.Fatal("skipped worker sent a request"); return 500, "{}" })
			steps := autoCacheClaimSteps()
			steps = append(steps, autoCacheAllowedSteps(tc.enabled, tc.platform)...)
			steps = append(steps, degradationRunSQLStep{contains: `UPDATE "account_cache_tasks"`, check: func(_ context.Context, _ string, args []driver.NamedValue) {
				skipped := false
				for _, a := range args {
					skipped = skipped || a.Value == "skipped"
				}
				if !skipped {
					t.Fatal(args)
				}
			}})
			s.stations, _ = newDegradationRunSQL(t, steps...)
			if err := s.RunDueNewAccountCacheTests(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestNewAccountCacheWorkerDurableSanitizedResultAndNoPaidRetry(t *testing.T) {
	for _, paidError := range []bool{false, true} {
		t.Run(fmt.Sprintf("upstreamError=%v", paidError), func(t *testing.T) {
			calls := 0
			var saved string
			s := newAccountCacheIntegrationService(t, 0, func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/v1/admin/accounts/11":
					return 200, accountCacheIntegrationAccount("openai")
				case "/api/v1/admin/accounts/11/models":
					return 200, `{"code":0,"data":["candidate"]}`
				case "/v1/chat/completions":
					calls++
					if paidError {
						return 429, `{"error":{"message":"fixture-upstream-key must never be persisted"}}`
					}
					cached := 0
					if calls > 1 {
						cached = 1024
					}
					return 200, fmt.Sprintf(`{"model":"candidate","choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2048,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":%d}}}`, cached)
				default:
					t.Fatalf("unexpected fixture route %s", r.URL.Path)
					return 404, "{}"
				}
			})
			encrypted, err := s.cipher.Encrypt("fixture-admin-key")
			if err != nil {
				t.Fatal(err)
			}
			steps := autoCacheClaimSteps()
			steps = append(steps, autoCacheAllowedSteps(true, "openai")...)
			for i := 0; i < 5; i++ {
				steps = append(steps, degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(1), "https://cache-probe.invalid", encrypted}}})
			}
			steps = append(steps, degradationRunSQLStep{contains: `UPDATE "account_cache_tasks"`, check: func(ctx context.Context, _ string, args []driver.NamedValue) {
				if ctx.Err() != nil {
					t.Fatal(ctx.Err())
				}
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 11*time.Second {
					t.Fatal("save is not bounded")
				}
				completed := false
				for _, a := range args {
					completed = completed || a.Value == "completed"
					if value, ok := a.Value.(string); ok && strings.HasPrefix(value, "{") {
						saved = value
					}
				}
				if !completed || saved == "" || strings.Contains(saved, "fixture-upstream-key") || strings.Contains(saved, "fixture-admin-key") {
					t.Fatalf("unsafe/missing saved result: %v", args)
				}
			}}, degradationRunSQLStep{contains: `UPDATE "account_cache_tasks"`}, degradationRunSQLStep{contains: `FROM "account_cache_tasks"`, columns: []string{"id"}})
			s.stations, _ = newDegradationRunSQL(t, steps...)
			if err := s.RunDueNewAccountCacheTests(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := s.RunDueNewAccountCacheTests(context.Background()); err != nil {
				t.Fatal(err)
			}
			var result AccountCacheProbeResult
			if err := json.Unmarshal([]byte(saved), &result); err != nil {
				t.Fatal(err)
			}
			expected := 3
			verdict := "hit"
			if paidError {
				expected = 1
				verdict = "error"
			}
			if calls != expected || len(result.Calls) != expected || result.Verdict != verdict || result.AccountID != 11 {
				t.Fatalf("calls=%d result=%+v", calls, result)
			}
		})
	}
}
func TestNewAccountCacheWorkerNoUnboundedOverlap(t *testing.T) {
	s := &Service{}
	s.newAccountCacheMu.Lock()
	defer s.newAccountCacheMu.Unlock()
	if err := s.RunDueNewAccountCacheTests(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestNewAccountCacheLatestReadsStoredResultWithoutTestingAgain(t *testing.T) {
	now := time.Now()
	repo, _ := newDegradationRunSQL(t,
		degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		degradationRunSQLStep{contains: `FROM "account_cache_tasks"`, columns: []string{"id", "station_id", "account_external_id", "status", "result_json", "finished_at"}, rows: [][]driver.Value{{int64(7), int64(1), int64(11), "completed", `{"account_id":11,"verdict":"inconclusive","calls":[]}`, now}}},
	)
	s := &Service{stations: repo}
	view, err := s.LatestNewAccountCacheResult(context.Background(), 1, 11)
	if err != nil || view == nil || view.Result == nil || view.Result.Verdict != "inconclusive" || view.AccountCacheTask.Status != "completed" {
		t.Fatal(view, err)
	}
}
