package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func cacheProbeAccountingInt(value int64) *int64 { return &value }

func cacheProbeAssertAccounting(t *testing.T, usage accountCacheProbeUsage, total, read, uncached, creation, output *int64) {
	t.Helper()
	for _, field := range []struct {
		name string
		got  *int64
		want *int64
	}{
		{"total", usage.InputTokens, total}, {"read", usage.CachedTokens, read},
		{"uncached", usage.UncachedInputTokens, uncached}, {"creation", usage.CacheCreationTokens, creation},
		{"output", usage.OutputTokens, output},
	} {
		if (field.got == nil) != (field.want == nil) || (field.got != nil && *field.got != *field.want) {
			t.Fatalf("%s got=%v want=%v usage=%+v", field.name, field.got, field.want, usage)
		}
	}
}

func TestAccountCacheProbeNormalizedAccountingPreservesUnknownAndZero(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, raw                  string
		total, read, uncached, write, output *int64
	}{
		{"chat-native-total-already-includes-read", "chat", `{"prompt_tokens":4096,"prompt_tokens_details":{"cached_tokens":1024},"completion_tokens":2}`, cacheProbeAccountingInt(4096), cacheProbeAccountingInt(1024), nil, nil, cacheProbeAccountingInt(2)},
		{"responses-explicit-zero-write", "responses", `{"input_tokens":4096,"input_tokens_details":{"cached_tokens":1024},"cache_creation_input_tokens":0,"output_tokens":2}`, cacheProbeAccountingInt(4096), cacheProbeAccountingInt(1024), cacheProbeAccountingInt(3072), cacheProbeAccountingInt(0), cacheProbeAccountingInt(2)},
		{"openai-compatible-write-is-not-added-again", "responses", `{"input_tokens":4096,"input_tokens_details":{"cached_tokens":1024,"cache_creation_tokens":256},"output_tokens":2}`, cacheProbeAccountingInt(4096), cacheProbeAccountingInt(1024), cacheProbeAccountingInt(2816), cacheProbeAccountingInt(256), cacheProbeAccountingInt(2)},
		{"native-zero-cache-is-real-zero", "chat", `{"prompt_tokens":4096,"prompt_tokens_details":{"cached_tokens":0},"cache_creation_tokens":0}`, cacheProbeAccountingInt(4096), cacheProbeAccountingInt(0), cacheProbeAccountingInt(4096), cacheProbeAccountingInt(0), nil},
		{"openai-missing-read-is-unknown", "responses", `{"input_tokens":4096,"output_tokens":2}`, cacheProbeAccountingInt(4096), nil, nil, nil, cacheProbeAccountingInt(2)},
		{"openai-null-is-unknown", "responses", `{"input_tokens":null,"input_tokens_details":{"cached_tokens":null},"cache_creation_input_tokens":null}`, nil, nil, nil, nil, nil},
		{"anthropic-adds-base-read-and-write", "anthropic", `{"input_tokens":32,"cache_read_input_tokens":1024,"cache_creation_input_tokens":2048,"output_tokens":2}`, cacheProbeAccountingInt(3104), cacheProbeAccountingInt(1024), cacheProbeAccountingInt(32), cacheProbeAccountingInt(2048), cacheProbeAccountingInt(2)},
		{"anthropic-write-children-are-not-double-counted", "anthropic", `{"input_tokens":32,"cache_read_input_tokens":1024,"cache_creation_input_tokens":2048,"cache_creation":{"ephemeral_5m_input_tokens":2000,"ephemeral_1h_input_tokens":48},"output_tokens":2}`, cacheProbeAccountingInt(3104), cacheProbeAccountingInt(1024), cacheProbeAccountingInt(32), cacheProbeAccountingInt(2048), cacheProbeAccountingInt(2)},
		{"anthropic-complete-write-breakdown-without-parent", "anthropic", `{"input_tokens":32,"cache_read_input_tokens":1024,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":100}}`, cacheProbeAccountingInt(1356), cacheProbeAccountingInt(1024), cacheProbeAccountingInt(32), cacheProbeAccountingInt(300), nil},
		{"anthropic-partial-breakdown-remains-unknown", "anthropic", `{"input_tokens":32,"cache_read_input_tokens":1024,"cache_creation":{"ephemeral_5m_input_tokens":200}}`, nil, cacheProbeAccountingInt(1024), cacheProbeAccountingInt(32), nil, nil},
		{"anthropic-missing-read-remains-unknown", "anthropic", `{"input_tokens":32,"cache_creation_input_tokens":2048}`, nil, nil, cacheProbeAccountingInt(32), cacheProbeAccountingInt(2048), nil},
		{"anthropic-missing-base-remains-unknown", "anthropic", `{"cache_read_input_tokens":1024,"cache_creation_input_tokens":2048}`, nil, cacheProbeAccountingInt(1024), nil, cacheProbeAccountingInt(2048), nil},
		{"anthropic-zero-components-are-known", "anthropic", `{"input_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":0}`, cacheProbeAccountingInt(0), cacheProbeAccountingInt(0), cacheProbeAccountingInt(0), cacheProbeAccountingInt(0), cacheProbeAccountingInt(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage accountCacheProbeUsage
			var err error
			if tc.protocol == "anthropic" {
				usage, err = parseAccountCacheAnthropicUsage(json.RawMessage(tc.raw))
			} else {
				usage, err = parseAccountCacheUsage(json.RawMessage(tc.raw), tc.protocol == "responses")
			}
			if err != nil {
				t.Fatal(err)
			}
			cacheProbeAssertAccounting(t, usage, tc.total, tc.read, tc.uncached, tc.write, tc.output)
		})
	}
}

func TestAccountCacheProbeRejectsInvalidAccounting(t *testing.T) {
	for _, tc := range []struct{ name, protocol, raw string }{
		{"negative-input", "chat", `{"prompt_tokens":-1}`},
		{"negative-read", "responses", `{"input_tokens":4096,"input_tokens_details":{"cached_tokens":-1}}`},
		{"negative-write", "responses", `{"input_tokens":4096,"cache_creation_tokens":-1}`},
		{"fractional-usage", "chat", `{"prompt_tokens":2.5}`},
		{"integer-overflow", "chat", `{"prompt_tokens":9223372036854775808}`},
		{"read-exceeds-total", "responses", `{"input_tokens":1024,"input_tokens_details":{"cached_tokens":1025}}`},
		{"read-plus-write-exceeds-total", "responses", `{"input_tokens":1024,"input_tokens_details":{"cached_tokens":1000},"cache_creation_tokens":25}`},
		{"native-zero-conflicting-alias", "chat", `{"prompt_tokens":4096,"prompt_tokens_details":{"cached_tokens":0},"cache_read_input_tokens":512}`},
		{"write-conflicting-alias", "responses", `{"input_tokens":4096,"input_tokens_details":{"cached_tokens":1024,"cache_creation_tokens":0},"cache_creation_input_tokens":20}`},
		{"anthropic-negative-read", "anthropic", `{"input_tokens":32,"cache_read_input_tokens":-1,"cache_creation_input_tokens":0}`},
		{"anthropic-total-overflow", "anthropic", `{"input_tokens":9223372036854775807,"cache_read_input_tokens":1,"cache_creation_input_tokens":0}`},
		{"anthropic-child-overflow", "anthropic", `{"input_tokens":0,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":9223372036854775807,"ephemeral_1h_input_tokens":1}}`},
		{"anthropic-child-parent-conflict", "anthropic", `{"input_tokens":32,"cache_read_input_tokens":1024,"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":1}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.protocol == "anthropic" {
				_, err = parseAccountCacheAnthropicUsage(json.RawMessage(tc.raw))
			} else {
				_, err = parseAccountCacheUsage(json.RawMessage(tc.raw), tc.protocol == "responses")
			}
			if !errors.Is(err, errAccountCacheProbeInvalidUsage) {
				t.Fatalf("unsafe usage accepted: %v", err)
			}
		})
	}
}

func cacheProbeAnthropicConversationSSE(round int) string {
	cached, creation := 0, 2048
	if round > 1 {
		cached, creation = 2048, 0
	}
	return fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_%d\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":32,\"cache_read_input_tokens\":%d,\"cache_creation_input_tokens\":%d,\"output_tokens\":1}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\",\"text\":\"private-\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"sse-reply-%d\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\"}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{},\"usage\":{\"input_tokens\":33,\"cache_read_input_tokens\":%d,\"cache_creation_input_tokens\":%d,\"output_tokens\":2}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", round, cached, creation, round, cached, creation)
}

func TestRunAccountCacheProbeAnthropicSSECumulativeUsageAndRealReply(t *testing.T) {
	requests := 0
	s := newAccountCacheIntegrationService(t, 3, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/v1/admin/accounts/11":
			return http.StatusOK, cacheProbeConversationAccount("anthropic", "apikey", "candidate", "claude-sonnet-4-6", `{}`)
		case "/api/v1/admin/accounts/11/models":
			return http.StatusOK, `{"code":0,"data":["candidate"]}`
		case "/v1/messages":
			requests++
			var body struct {
				Messages []cacheProbeConversationWireMessage `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			for i := 1; i < len(body.Messages); i += 2 {
				if body.Messages[i].Role != "assistant" || cacheProbeConversationText(t, body.Messages[i].Content) != fmt.Sprintf("private-sse-reply-%d", i/2+1) {
					t.Fatal("streamed real assistant output was not carried to the next round")
				}
			}
			return http.StatusOK, cacheProbeAnthropicConversationSSE(requests)
		default:
			t.Fatalf("unexpected route: %s", r.URL.Path)
			return http.StatusNotFound, ""
		}
	})
	result, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", "auto")
	if err != nil || result.Verdict != "hit" || requests != 3 {
		t.Fatalf("SSE run failed: %+v err=%v", result, err)
	}
	for _, call := range result.Calls {
		if call.InputTokens == nil || *call.InputTokens != 2081 || call.UncachedInputTokens == nil || *call.UncachedInputTokens != 33 || call.OutputTokens == nil || *call.OutputTokens != 3 {
			t.Fatalf("cumulative stream usage was summed or lost: %+v", call)
		}
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), "private-sse-reply") {
		t.Fatal("streamed assistant output escaped result")
	}
}

func TestRunAccountCacheProbeAnthropicMissingComponentsStopUnknown(t *testing.T) {
	for _, rawUsage := range []string{
		`{"input_tokens":32,"cache_creation_input_tokens":2048,"output_tokens":1}`,
		`{"input_tokens":32,"cache_read_input_tokens":2048,"output_tokens":1}`,
		`{"input_tokens":32,"cache_read_input_tokens":2048,"cache_creation":{"ephemeral_5m_input_tokens":0},"output_tokens":1}`,
	} {
		t.Run(rawUsage, func(t *testing.T) {
			requests := 0
			s := newAccountCacheIntegrationService(t, 3, func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/v1/admin/accounts/11":
					return http.StatusOK, cacheProbeConversationAccount("anthropic", "apikey", "candidate", "claude-sonnet-4-6", `{}`)
				case "/api/v1/admin/accounts/11/models":
					return http.StatusOK, `{"code":0,"data":["candidate"]}`
				case "/v1/messages":
					requests++
					return http.StatusOK, fmt.Sprintf(`{"id":"msg_unknown","type":"message","model":"claude-sonnet-4-6","content":[{"type":"text","text":"READY"}],"stop_reason":"end_turn","usage":%s}`, rawUsage)
				default:
					t.Fatalf("unexpected route: %s", r.URL.Path)
					return http.StatusNotFound, ""
				}
			})
			result, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", "auto", 5)
			if err != nil || result.Verdict != "inconclusive" || requests != 1 || len(result.Calls) != 1 || result.Calls[0].UsageAvailable || result.Calls[0].InputTokens != nil {
				t.Fatalf("missing usage was treated as zero: %+v err=%v requests=%d", result, err, requests)
			}
		})
	}
}

func TestAccountCacheProbeAnthropicCompletionAndPrivateOutput(t *testing.T) {
	valid := cacheProbeConversationResponse("anthropic", "claude-sonnet-4-6", "private-internal-output", 1)
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"missing-stop", strings.Replace(valid, `,"stop_reason":"end_turn"`, "", 1), errAccountCacheProbeIncomplete},
		{"truncated", strings.Replace(valid, `"end_turn"`, `"max_tokens"`, 1), errAccountCacheProbeTruncated},
		{"empty", strings.Replace(valid, `private-internal-output`, "", 1), errAccountCacheProbeEmpty},
		{"sse-missing-terminal", strings.Replace(cacheProbeAnthropicConversationSSE(1), "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "", 1), errAccountCacheProbeIncomplete},
		{"sse-done-is-not-native-terminal", strings.Replace(cacheProbeAnthropicConversationSSE(1), "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "data: [DONE]\n\n", 1), errAccountCacheProbeIncomplete},
		{"sse-no-finish-reason", strings.Replace(cacheProbeAnthropicConversationSSE(1), `"stop_reason":"end_turn"`, `"stop_reason":null`, 1), errAccountCacheProbeIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseAccountCacheProbeUsageForProtocol([]byte(tc.body), "anthropic")
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		})
	}
	usage, err := parseAccountCacheProbeUsageForProtocol([]byte(valid), "anthropic")
	if err != nil || usage.OutputText != "private-internal-output" {
		t.Fatalf("private output missing: %+v err=%v", usage, err)
	}
	encoded, _ := json.Marshal(usage)
	if strings.Contains(string(encoded), "private-internal-output") || strings.Contains(string(encoded), "OutputText") {
		t.Fatal("private usage output was JSON serializable")
	}
}

func TestAccountCacheProbeResponsesSSEUsesCompletedOutputNotPartialDelta(t *testing.T) {
	completed := cacheProbeConversationResponse("responses", "gpt-4o", "actual-completed-answer", 1)
	body := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial-different-answer\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + completed + "}\n\n"
	usage, err := parseAccountCacheProbeUsageForProtocol([]byte(body), "responses")
	if err != nil || usage.OutputText != "actual-completed-answer" {
		t.Fatalf("completed real response was replaced: %+v err=%v", usage, err)
	}
}
