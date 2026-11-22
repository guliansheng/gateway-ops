package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestNewAccountCacheWorkerClaudeHonorsAuthorizedFiveRounds(t *testing.T) {
	calls := 0
	saved := ""
	s := newAccountCacheIntegrationService(t, 0, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/v1/admin/accounts/11":
			return 200, accountCacheIntegrationAccount("anthropic")
		case "/api/v1/admin/accounts/11/models":
			return 200, `{"code":0,"data":["candidate"]}`
		case "/v1/messages":
			calls++
			read, creation := 8192, 0
			if calls == 1 {
				read, creation = 0, 8192
			}
			return 200, fmt.Sprintf(`{"id":"claude-round-%d","type":"message","model":"candidate","role":"assistant","content":[{"type":"text","text":"private-conversation-output-%d"}],"stop_reason":"end_turn","usage":{"input_tokens":8,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"output_tokens":8}}`, calls, calls, read, creation)
		default:
			t.Fatalf("unexpected fixture route: %s", r.URL.Path)
			return 404, "{}"
		}
	})
	encrypted, err := s.cipher.Encrypt("fixture-admin-key")
	if err != nil {
		t.Fatal(err)
	}
	steps := autoCacheClaimSteps()
	steps[1].columns = append(steps[1].columns, "rounds")
	steps[1].rows[0] = append(steps[1].rows[0], int64(5))
	steps[1].rows[0][3] = "anthropic"
	steps[1].rows[0][5] = "anthropic"
	steps = append(steps, autoCacheAllowedSteps(true, "anthropic")...)
	for i := 0; i < 5; i++ {
		steps = append(steps, degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(1), "https://cache-probe.invalid", encrypted}}})
	}
	steps = append(steps, degradationRunSQLStep{contains: `UPDATE "account_cache_tasks"`, check: func(_ context.Context, _ string, args []driver.NamedValue) {
		for _, arg := range args {
			if text, ok := arg.Value.(string); ok && strings.HasPrefix(text, "{") {
				saved = text
			}
		}
	}})
	s.stations, _ = newDegradationRunSQL(t, steps...)
	if err := s.RunDueNewAccountCacheTests(context.Background()); err != nil {
		t.Fatal(err)
	}
	var result AccountCacheProbeResult
	if err := json.Unmarshal([]byte(saved), &result); err != nil {
		t.Fatal(err)
	}
	if calls != 5 || len(result.Calls) != 5 || result.Rounds != 5 || !result.Conversation || result.Verdict != "hit" {
		t.Fatalf("automatic Claude conversation did not honor saved five-round budget: calls=%d result=%+v", calls, result)
	}
	if strings.Contains(saved, "private-conversation-output") || strings.Contains(saved, "fixture-upstream-key") || strings.Contains(saved, "fixture-admin-key") {
		t.Fatalf("private context/credential leaked into persisted metadata: %s", saved)
	}
}
