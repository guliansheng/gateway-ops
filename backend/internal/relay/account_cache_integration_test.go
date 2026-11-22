package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/guliansheng/gateway-ops/internal/crypto"
)

// This transport never opens a socket. A regression to a different account,
// admin test, public group route, or external provider fails closed.
type accountCacheIntegrationTransport func(*http.Request) (*http.Response, error)

func (f accountCacheIntegrationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newAccountCacheIntegrationService(t *testing.T, stationReads int, handler func(*http.Request) (int, string)) *Service {
	t.Helper()
	cipher, err := crypto.NewCipher("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cipher.Encrypt("fixture-admin-key")
	if err != nil {
		t.Fatal(err)
	}
	steps := make([]degradationRunSQLStep, stationReads)
	for i := range steps {
		steps[i] = degradationRunSQLStep{
			contains: `FROM "relay_stations"`,
			columns:  []string{"id", "base_url", "api_key_cipher"},
			rows:     [][]driver.Value{{int64(1), "https://cache-probe.invalid", encrypted}},
		}
	}
	// The SQL fixture rejects every unexpected statement, including result
	// inserts, automatic disable, and any mutation of quality-test state.
	repo, _ := newDegradationRunSQL(t, steps...)
	transport := accountCacheIntegrationTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "cache-probe.invalid" {
			t.Errorf("unexpected network target %s", r.URL.Host)
			return nil, errors.New("network is forbidden in cache probe fixture")
		}
		code, body := handler(r)
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	return &Service{stations: repo, cipher: cipher, client: &http.Client{Transport: transport}}
}

func accountCacheIntegrationAccount(platform string) string {
	return fmt.Sprintf(`{"code":0,"data":{"id":11,"name":"fixture-account","type":"apikey","platform":%q,"credentials":{"base_url":"https://cache-probe.invalid/v1","api_key":"fixture-upstream-key","model_mapping":{"candidate":"mapped-candidate"}},"extra":{"openai_responses_supported":false}}}`, platform)
}

func TestRunAccountCacheProbeUsesSelectedAccountAndNativeUsage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		protocol     string
		verdict      string
		calls        int
		cached       string
		input        int
		changedModel bool
		httpError    bool
	}{
		{name: "warm-hit", verdict: "hit", calls: 3, cached: `,"prompt_tokens_details":{"cached_tokens":1024}`, input: 2048},
		{name: "responses-hit", protocol: "responses", verdict: "hit", calls: 3, input: 2048},
		{name: "explicit-zero", verdict: "miss", calls: 3, cached: `,"prompt_tokens_details":{"cached_tokens":0}`, input: 2048},
		{name: "missing-is-unknown-and-stops", verdict: "inconclusive", calls: 1, input: 2048},
		{name: "short-input-stops", verdict: "inconclusive", calls: 1, cached: `,"prompt_tokens_details":{"cached_tokens":0}`, input: 512},
		{name: "actual-model-changed", verdict: "inconclusive", calls: 2, cached: `,"prompt_tokens_details":{"cached_tokens":0}`, input: 2048, changedModel: true},
		{name: "no-hidden-retry", verdict: "error", calls: 1, httpError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests, detailReads, modelReads := 0, 0, 0
			var firstPrefix string
			s := newAccountCacheIntegrationService(t, 3, func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/v1/admin/accounts/11":
					detailReads++
					if r.Method != http.MethodGet || r.Header.Get("x-api-key") != "fixture-admin-key" {
						t.Error("account preflight used wrong admin credentials")
					}
					return http.StatusOK, accountCacheIntegrationAccount("openai")
				case "/api/v1/admin/accounts/11/models":
					modelReads++
					return http.StatusOK, `{"code":0,"data":["candidate"]}`
				case "/v1/chat/completions", "/v1/responses":
					requests++
					if tc.protocol == "responses" && r.URL.Path != "/v1/responses" {
						t.Error("Responses probe used a different protocol")
					}
					if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer fixture-upstream-key" || r.Header.Get("x-api-key") != "" {
						t.Error("probe did not use only the selected upstream credential")
					}
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatal(err)
					}
					var payload struct {
						Model    string `json:"model"`
						Messages []struct {
							Role    string `json:"role"`
							Content string `json:"content"`
						} `json:"messages"`
						Input []struct {
							Role    string `json:"role"`
							Content string `json:"content"`
						} `json:"input"`
					}
					if err := json.Unmarshal(raw, &payload); err != nil || payload.Model != "mapped-candidate" {
						t.Fatal("probe lost selected model mapping")
					}
					if tc.protocol == "responses" {
						if len(payload.Input) != requests*2 || !strings.Contains(payload.Input[0].Content, "run=") {
							t.Fatal("Responses probe lost conversation history or synthetic long prefix")
						}
						if firstPrefix == "" {
							firstPrefix = payload.Input[0].Content
						} else if firstPrefix != payload.Input[0].Content {
							t.Fatal("Responses probe changed its stable prefix")
						}
						cached := 0
						if requests > 1 {
							cached = 1024
						}
						return http.StatusOK, fmt.Sprintf(`{"id":"resp_%d","model":"candidate-resolved-snapshot","status":"completed","output":[{"type":"message","status":"completed","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":2048,"input_tokens_details":{"cached_tokens":%d},"output_tokens":1}}`, requests, cached)
					}
					if len(payload.Messages) != requests*2 || !strings.Contains(payload.Messages[0].Content, "run=") {
						t.Fatal("Chat probe lost conversation history or synthetic long prefix")
					}
					if firstPrefix == "" {
						firstPrefix = payload.Messages[0].Content
					} else if firstPrefix != payload.Messages[0].Content {
						t.Fatal("Chat probe changed its stable prefix")
					}
					if tc.httpError {
						return http.StatusTooManyRequests, `{"error":{"message":"fixture-upstream-key must not escape"}}`
					}
					actualModel := "candidate-resolved-snapshot"
					if tc.changedModel && requests > 1 {
						actualModel = "other-snapshot"
					}
					cached := tc.cached
					if tc.name == "warm-hit" && requests == 1 {
						cached = `,"prompt_tokens_details":{"cached_tokens":0}`
					}
					return http.StatusOK, fmt.Sprintf(`{"id":"req_%d","model":%q,"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":1%s}}`, requests, actualModel, tc.input, cached)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					return http.StatusNotFound, `{}`
				}
			})
			protocol := tc.protocol
			if protocol == "" {
				protocol = "chat"
			}
			result, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", protocol)
			if err != nil || result.Verdict != tc.verdict || len(result.Calls) != tc.calls || requests != tc.calls {
				t.Fatalf("verdict=%q calls=%d requests=%d err=%v reason=%s", result.Verdict, len(result.Calls), requests, err, result.Reason)
			}
			if detailReads != 2 || modelReads != 1 || !result.DirectUpstream || result.AccountID != 11 || result.RequestedModel != "candidate" || result.StartedAt.IsZero() || result.FinishedAt.Before(result.StartedAt) {
				t.Fatalf("invalid run identity/lifecycle: %+v detail=%d models=%d", result, detailReads, modelReads)
			}
			if tc.name == "missing-is-unknown-and-stops" && (result.Calls[0].CachedTokens != nil || result.Calls[0].UsageAvailable) {
				t.Fatal("missing cache usage was reported as an explicit zero")
			}
			encoded, _ := json.Marshal(result)
			if strings.Contains(string(encoded), "fixture-upstream-key") || strings.Contains(string(encoded), "fixture-admin-key") {
				t.Fatal("result leaked fixture credentials")
			}
		})
	}
}

func TestRunAccountCacheProbeRejectsUnsupportedAccountBeforeModelCalls(t *testing.T) {
	requests := 0
	s := newAccountCacheIntegrationService(t, 1, func(r *http.Request) (int, string) {
		requests++
		if r.URL.Path != "/api/v1/admin/accounts/11" {
			t.Errorf("unsupported account caused request to %s", r.URL.Path)
		}
		return http.StatusOK, accountCacheIntegrationAccount("gemini")
	})
	if _, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", "chat"); err == nil || requests != 1 {
		t.Fatalf("unsupported account err=%v requests=%d", err, requests)
	}
}

func TestRunAccountCacheProbeBusyRefusesBeforeAnyNetworkOrSQL(t *testing.T) {
	s := newAccountCacheIntegrationService(t, 0, func(*http.Request) (int, string) {
		t.Error("busy probe attempted a network request")
		return http.StatusInternalServerError, ""
	})
	for i := range s.manualDegradationSlots {
		s.manualDegradationSlots[i].Lock()
		defer s.manualDegradationSlots[i].Unlock()
	}
	if _, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", "chat"); !errors.Is(err, ErrAccountCacheProbeBusy) {
		t.Fatalf("busy err=%v", err)
	}
}
