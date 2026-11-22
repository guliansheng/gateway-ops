package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

type cacheProbeConversationWireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func cacheProbeConversationText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		t.Fatalf("invalid text content: %v", err)
	}
	var result strings.Builder
	for _, block := range blocks {
		if block.Type == "text" {
			result.WriteString(block.Text)
		}
	}
	return result.String()
}

func cacheProbeAssertEphemeralBlock(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var blocks []struct {
		Type         string            `json:"type"`
		Text         string            `json:"text"`
		CacheControl map[string]string `json:"cache_control"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil || len(blocks) != 1 {
		t.Fatalf("expected one cacheable text block: %s err=%v", raw, err)
	}
	if blocks[0].Type != "text" || blocks[0].Text == "" || len(blocks[0].CacheControl) != 1 || blocks[0].CacheControl["type"] != "ephemeral" {
		t.Fatalf("unsafe cache control: %+v", blocks)
	}
}

func cacheProbeConversationAccount(platform, accountType, selected, mapped, extra string) string {
	return fmt.Sprintf(`{"code":0,"data":{"id":11,"name":"conversation-fixture","type":%q,"platform":%q,"credentials":{"base_url":"https://cache-probe.invalid/v1","api_key":"fixture-upstream-key","model_mapping":{%q:%q}},"extra":%s}}`, accountType, platform, selected, mapped, extra)
}

func cacheProbeConversationResponse(protocol, actualModel, output string, round int) string {
	cached, creation := 0, 2048
	if round > 1 {
		cached, creation = 2048, 0
	}
	switch protocol {
	case "anthropic":
		return fmt.Sprintf(`{"id":"msg_%d","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":32,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"output_tokens":2}}`, round, actualModel, output, cached, creation)
	case "responses":
		return fmt.Sprintf(`{"id":"resp_%d","model":%q,"status":"completed","output":[{"type":"message","status":"completed","content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":4096,"input_tokens_details":{"cached_tokens":%d},"output_tokens":2}}`, round, actualModel, output, cached)
	default:
		return fmt.Sprintf(`{"id":"chat_%d","model":%q,"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":4096,"prompt_tokens_details":{"cached_tokens":%d},"completion_tokens":2}}`, round, actualModel, output, cached)
	}
}

func TestRunAccountCacheProbeConversationRoundsAndPlatformProtocols(t *testing.T) {
	for _, tc := range []struct {
		name, platform, protocol, model, mapped, actualModel, extra string
	}{
		{"openai-chat-auto-ignores-claude-alias", "openai", "chat", "claude-public-alias", "gpt-4o", "gpt-4o-2024-08-06", `{"openai_responses_supported":false}`},
		{"openai-responses-auto-ignores-claude-alias", "openai", "responses", "claude-public-alias", "gpt-4o", "gpt-4o-2024-08-06", `{"openai_responses_mode":"force_responses"}`},
		{"anthropic-auto-ignores-gpt-alias", "anthropic", "anthropic", "gpt-public-alias", "claude-sonnet-4-6", "claude-sonnet-4-6", `{}`},
	} {
		for rounds := 3; rounds <= 5; rounds++ {
			t.Run(fmt.Sprintf("%s/%d", tc.name, rounds), func(t *testing.T) {
				requests := 0
				var prefix string
				var questions []string
				s := newAccountCacheIntegrationService(t, 3, func(r *http.Request) (int, string) {
					switch r.URL.Path {
					case "/api/v1/admin/accounts/11":
						if r.Header.Get("x-api-key") != "fixture-admin-key" || r.Header.Get("Authorization") != "" {
							t.Fatal("account lookup lost administrator authorization boundary")
						}
						return http.StatusOK, cacheProbeConversationAccount(tc.platform, "apikey", tc.model, tc.mapped, tc.extra)
					case "/api/v1/admin/accounts/11/models":
						return http.StatusOK, fmt.Sprintf(`{"code":0,"data":[%q]}`, tc.model)
					case "/v1/chat/completions", "/v1/responses", "/v1/messages":
						requests++
						expectedPath := map[string]string{"chat": "/v1/chat/completions", "responses": "/v1/responses", "anthropic": "/v1/messages"}[tc.protocol]
						if r.Method != http.MethodPost || r.URL.Path != expectedPath {
							t.Fatalf("wrong paid route: %s %s", r.Method, r.URL.Path)
						}
						if tc.protocol == "anthropic" {
							if r.Header.Get("x-api-key") != "fixture-upstream-key" || r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
								t.Fatal("Messages request did not use native API-key headers")
							}
						} else if r.Header.Get("Authorization") != "Bearer fixture-upstream-key" || r.Header.Get("x-api-key") != "" || r.Header.Get("anthropic-version") != "" {
							t.Fatal("OpenAI request crossed its credential boundary")
						}
						var payload struct {
							Model    string                              `json:"model"`
							System   json.RawMessage                     `json:"system"`
							Messages []cacheProbeConversationWireMessage `json:"messages"`
							Input    []cacheProbeConversationWireMessage `json:"input"`
						}
						if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Model != tc.mapped {
							t.Fatalf("mapping/request body invalid: model=%q err=%v", payload.Model, err)
						}
						messages := payload.Messages
						var currentPrefix string
						if tc.protocol == "responses" {
							messages = payload.Input
						}
						if tc.protocol == "anthropic" {
							cacheProbeAssertEphemeralBlock(t, payload.System)
							currentPrefix = cacheProbeConversationText(t, payload.System)
							cacheProbeAssertEphemeralBlock(t, messages[len(messages)-1].Content)
						} else {
							if len(messages) == 0 || messages[0].Role != "system" {
								t.Fatal("missing stable system prefix")
							}
							currentPrefix = cacheProbeConversationText(t, messages[0].Content)
							messages = messages[1:]
						}
						if prefix == "" {
							prefix = currentPrefix
						} else if prefix != currentPrefix {
							t.Fatal("system prefix changed between conversational rounds")
						}
						if !strings.Contains(prefix, "run=") || len(messages) != requests*2-1 {
							t.Fatalf("conversation history missing: round=%d messages=%d", requests, len(messages))
						}
						for i, message := range messages {
							text := cacheProbeConversationText(t, message.Content)
							if i%2 == 0 {
								if message.Role != "user" {
									t.Fatalf("role %d=%q, want user", i, message.Role)
								}
								if i < len(messages)-1 && text != questions[i/2] {
									t.Fatal("a previous user question was altered")
								}
							} else if message.Role != "assistant" || text != fmt.Sprintf("private-conversation-reply-%d", i/2+1) {
								t.Fatalf("round %d lost actual assistant output at message %d", requests, i)
							}
						}
						question := cacheProbeConversationText(t, messages[len(messages)-1].Content)
						for _, previous := range questions {
							if question == previous {
								t.Fatal("a later round repeated an independent request body")
							}
						}
						if requests > 1 && !strings.Contains(question, "preceding answer") {
							t.Fatal("later question does not depend on conversation context")
						}
						questions = append(questions, question)
						return http.StatusOK, cacheProbeConversationResponse(tc.protocol, tc.actualModel, fmt.Sprintf("private-conversation-reply-%d", requests), requests)
					default:
						t.Fatalf("unexpected route: %s", r.URL.Path)
						return http.StatusNotFound, ""
					}
				})
				var result AccountCacheProbeResult
				var err error
				if rounds == 3 {
					result, err = s.RunAccountCacheProbe(context.Background(), 1, 11, tc.model, "auto")
				} else {
					result, err = s.RunAccountCacheProbe(context.Background(), 1, 11, tc.model, "auto", rounds)
				}
				if err != nil || result.Verdict != "hit" || result.Protocol != tc.protocol || result.Rounds != rounds || !result.Conversation || result.UsageAccounting != "sub2api" || len(result.Calls) != rounds || requests != rounds {
					t.Fatalf("invalid conversational result: %+v err=%v requests=%d", result, err, requests)
				}
				for _, call := range result.Calls {
					wantTotal := int64(4096)
					if tc.protocol == "anthropic" {
						wantTotal = 2080
					}
					if !call.UsageAvailable || call.InputTokens == nil || *call.InputTokens != wantTotal {
						t.Fatalf("invalid normalized input: %+v", call)
					}
					if tc.protocol != "anthropic" && (call.CacheCreationTokens != nil || call.UncachedInputTokens != nil) {
						t.Fatal("missing OpenAI write usage was fabricated")
					}
				}
				encoded, _ := json.Marshal(result)
				for _, private := range []string{"private-conversation-reply", "GatewayOps cache diagnostic", "Record 0001", "For diagnostic round", "fixture-upstream-key", "fixture-admin-key"} {
					if strings.Contains(string(encoded), private) {
						t.Fatalf("result exposed private conversation material %q", private)
					}
				}
			})
		}
	}
}

func TestRunAccountCacheProbeRejectsInvalidRoundsAndProtocolBeforeRequests(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol string
		rounds   []int
	}{
		{"negative", "auto", []int{-1}}, {"zero", "auto", []int{0}}, {"too-few", "auto", []int{2}},
		{"too-many", "auto", []int{6}}, {"multiple", "auto", []int{3, 4}}, {"invalid-protocol", "model-guessed-protocol", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAccountCacheIntegrationService(t, 0, func(*http.Request) (int, string) {
				t.Fatal("invalid options performed a request")
				return http.StatusInternalServerError, ""
			})
			if _, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", tc.protocol, tc.rounds...); err == nil {
				t.Fatal("invalid options were accepted")
			}
		})
	}
}

func TestRunAccountCacheProbeRejectsUnsupportedOrMismatchedAccountsBeforePaidRequests(t *testing.T) {
	for _, tc := range []struct{ platform, accountType, protocol string }{
		{"openai", "oauth", "auto"}, {"anthropic", "oauth", "auto"}, {"gemini", "apikey", "auto"},
		{"anthropic", "apikey", "chat"}, {"anthropic", "apikey", "responses"}, {"openai", "apikey", "anthropic"},
	} {
		t.Run(tc.platform+"/"+tc.accountType+"/"+tc.protocol, func(t *testing.T) {
			requests := 0
			s := newAccountCacheIntegrationService(t, 1, func(r *http.Request) (int, string) {
				requests++
				if r.URL.Path != "/api/v1/admin/accounts/11" {
					t.Fatalf("unsupported account reached %s", r.URL.Path)
				}
				return http.StatusOK, cacheProbeConversationAccount(tc.platform, tc.accountType, "candidate", "mapped-candidate", `{}`)
			})
			if _, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", tc.protocol); err == nil || requests != 1 {
				t.Fatalf("unsafe account accepted: err=%v requests=%d", err, requests)
			}
		})
	}
}

type cacheProbeEOFBody struct {
	io.Reader
	fullyRead *atomic.Bool
}

func (b cacheProbeEOFBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.fullyRead.Store(true)
	}
	return n, err
}
func (b cacheProbeEOFBody) Close() error { return nil }

func TestRunAccountCacheProbeReadsFullBodyBeforeNextRound(t *testing.T) {
	var fullyRead atomic.Bool
	fullyRead.Store(true)
	requests := 0
	s := newAccountCacheIntegrationService(t, 3, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/v1/admin/accounts/11":
			return http.StatusOK, accountCacheIntegrationAccount("openai")
		case "/api/v1/admin/accounts/11/models":
			return http.StatusOK, `{"code":0,"data":["candidate"]}`
		case "/v1/chat/completions":
			if !fullyRead.Load() {
				t.Fatal("a new round started before the preceding body reached EOF")
			}
			requests++
			fullyRead.Store(false)
			return http.StatusOK, cacheProbeConversationResponse("chat", "resolved-model", "READY", requests)
		default:
			t.Fatalf("unexpected route %s", r.URL.Path)
			return http.StatusNotFound, ""
		}
	})
	base := s.client.Transport
	s.client.Transport = accountCacheIntegrationTransport(func(r *http.Request) (*http.Response, error) {
		response, err := base.RoundTrip(r)
		if err == nil && r.Method == http.MethodPost {
			response.Body = cacheProbeEOFBody{Reader: response.Body, fullyRead: &fullyRead}
		}
		return response, err
	})
	result, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", "chat")
	if err != nil || result.Verdict != "hit" || requests != 3 || !fullyRead.Load() {
		t.Fatalf("EOF sequence failed: result=%+v err=%v requests=%d", result, err, requests)
	}
}

func TestRunAccountCacheProbeHTTPFailuresNeverRetryOrRedirect(t *testing.T) {
	for _, code := range []int{http.StatusPaymentRequired, http.StatusTooManyRequests, http.StatusTemporaryRedirect} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			requests := 0
			s := newAccountCacheIntegrationService(t, 3, func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/v1/admin/accounts/11":
					return http.StatusOK, accountCacheIntegrationAccount("openai")
				case "/api/v1/admin/accounts/11/models":
					return http.StatusOK, `{"code":0,"data":["candidate"]}`
				case "/v1/chat/completions":
					requests++
					return code, `{"error":{"message":"fixture-upstream-key private-upstream-error"}}`
				default:
					t.Fatalf("HTTP failure reached retry/redirect route %s", r.URL.Path)
					return http.StatusNotFound, ""
				}
			})
			base := s.client.Transport
			s.client.Transport = accountCacheIntegrationTransport(func(r *http.Request) (*http.Response, error) {
				response, err := base.RoundTrip(r)
				if err == nil && response.StatusCode == http.StatusTemporaryRedirect {
					response.Header.Set("Location", "https://cache-probe.invalid/paid-redirect")
				}
				return response, err
			})
			result, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", "chat", 5)
			if err != nil || result.Verdict != "error" || requests != 1 || len(result.Calls) != 1 || result.Calls[0].Error != fmt.Sprintf("上游返回 HTTP %d", code) {
				t.Fatalf("HTTP failure was retried: result=%+v err=%v requests=%d", result, err, requests)
			}
			encoded, _ := json.Marshal(result)
			if strings.Contains(string(encoded), "private-upstream-error") || strings.Contains(string(encoded), "fixture-upstream-key") {
				t.Fatal("upstream HTTP error details escaped")
			}
		})
	}
}

func TestRunAccountCacheProbeAnthropicInheritedCredentialAndSelectedMapping(t *testing.T) {
	requests, parentReads := 0, 0
	s := newAccountCacheIntegrationService(t, 3, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/v1/admin/accounts/11":
			return http.StatusOK, `{"code":0,"data":{"id":11,"parent_account_id":22,"name":"child","type":"apikey","platform":"anthropic","credentials":{"model_mapping":{"candidate":"claude-sonnet-4-6"}}}}`
		case "/api/v1/admin/accounts/22":
			parentReads++
			return http.StatusOK, `{"code":0,"data":{"id":22,"name":"parent","type":"apikey","platform":"anthropic","credentials":{"base_url":"https://cache-probe.invalid","api_key":"fixture-parent-key","model_mapping":{"candidate":"wrong-parent-model"}}}}`
		case "/api/v1/admin/accounts/11/models":
			return http.StatusOK, `{"code":0,"data":["candidate"]}`
		case "/v1/messages":
			requests++
			var body struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "claude-sonnet-4-6" || r.Header.Get("x-api-key") != "fixture-parent-key" || r.Header.Get("Authorization") != "" {
				t.Fatalf("inherited credential or selected mapping lost: model=%q err=%v", body.Model, err)
			}
			return http.StatusOK, cacheProbeConversationResponse("anthropic", "claude-sonnet-4-6", "READY", requests)
		default:
			t.Fatalf("unexpected inheritance route: %s", r.URL.Path)
			return http.StatusNotFound, ""
		}
	})
	result, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", "auto")
	if err != nil || result.Verdict != "hit" || requests != 3 || parentReads != 1 || result.AccountID != 11 {
		t.Fatalf("inheritance failed: result=%+v err=%v requests=%d parentReads=%d", result, err, requests, parentReads)
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), "fixture-parent-key") {
		t.Fatal("inherited credential escaped result")
	}
}
