package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAccountCacheProbePrefixIsBoundedAndLongEnough(t *testing.T) {
	prefix, err := accountCacheProbePrefix()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(prefix, "Record "); got != accountCacheProbeRecordCount {
		t.Fatalf("records=%d want=%d", got, accountCacheProbeRecordCount)
	}
	if got := estimateAccountCacheProbeTokens(prefix); got < accountCacheProbeTokenFloor {
		t.Fatalf("estimated tokens=%d want >=%d", got, accountCacheProbeTokenFloor)
	}
	other, err := accountCacheProbePrefix()
	if err != nil {
		t.Fatal(err)
	}
	if prefix == other {
		t.Fatal("probe prefixes unexpectedly reused nonce")
	}
}

func TestAccountCacheProbeBuildRequestUsesShortSafeOutput(t *testing.T) {
	for _, protocol := range []string{"chat", "responses"} {
		payload, endpoint, err := buildAccountCacheProbeRequest("https://example.test/v1", protocol, "gpt-4o", "stable prefix")
		if err != nil {
			t.Fatal(err)
		}
		if endpoint != "https://example.test/v1/"+map[string]string{"chat": "chat/completions", "responses": "responses"}[protocol] {
			t.Fatalf("endpoint=%q", endpoint)
		}
		var body map[string]any
		if err := json.Unmarshal(payload, &body); err != nil {
			t.Fatal(err)
		}
		if body["temperature"] != nil {
			t.Fatal("temperature is incompatible with some reasoning models")
		}
		if protocol == "chat" && body["max_completion_tokens"] != float64(128) {
			t.Fatalf("chat max tokens=%v", body["max_completion_tokens"])
		}
		if protocol == "responses" && body["max_output_tokens"] != float64(128) {
			t.Fatalf("responses max tokens=%v", body["max_output_tokens"])
		}
	}
}

func TestAccountCacheProbeCallMockJSONKeepsPrefixAndSeparatesZero(t *testing.T) {
	var mu sync.Mutex
	var prefixes []string
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer upstream-key" {
			t.Errorf("authorization header leaked or missing")
		}
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if len(body.Messages) != 2 || body.Messages[0].Role != "system" {
			t.Errorf("messages=%+v", body.Messages)
			return
		}
		mu.Lock()
		prefixes = append(prefixes, body.Messages[0].Content)
		calls++
		index := calls
		mu.Unlock()
		cached := 0
		if index == 3 {
			cached = 1024
		}
		// Duration must include reading the response body, not only HTTP headers.
		time.Sleep(25 * time.Millisecond)
		fmt.Fprintf(w, `{"id":"req_%d","model":"gpt-4o-2024-08-06","choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2048,"prompt_tokens_details":{"cached_tokens":%d},"completion_tokens":1}}`, index, cached)
	}))
	defer server.Close()
	prefix, err := accountCacheProbePrefix()
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{client: server.Client()}
	var got []AccountCacheProbeCall
	for i := 1; i <= 3; i++ {
		got = append(got, accountCacheProbeCall(nil, service, server.URL, "upstream-key", "chat", "gpt-4o", prefix, i))
	}
	if calls != 3 || len(got) != 3 {
		t.Fatalf("calls=%d got=%d", calls, len(got))
	}
	for i, call := range got {
		if call.Error != "" || !call.UsageAvailable || call.InputTokens == nil || *call.InputTokens != 2048 {
			t.Fatalf("call %d=%+v", i+1, call)
		}
		if call.DurationMS < 15 {
			t.Fatalf("call %d duration=%dms did not include response body", i+1, call.DurationMS)
		}
		if i == 0 && (call.CachedTokens == nil || *call.CachedTokens != 0) {
			t.Fatalf("zero cache usage was not preserved: %+v", call)
		}
	}
	for _, gotPrefix := range prefixes {
		if gotPrefix != prefix {
			t.Fatal("requests in one run did not share the exact prefix")
		}
	}
	if got[2].CachedTokens == nil || *got[2].CachedTokens != 1024 {
		t.Fatalf("cache usage=%v", got[2].CachedTokens)
	}
}

func TestAccountCacheProbeParsesCompletedJSONAndSSE(t *testing.T) {
	chatJSON := []byte(`{"id":"chatcmpl_1","model":"gpt-4o-2024-08-06","choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2048,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":1}}`)
	chat, err := parseAccountCacheProbeUsageForProtocol(chatJSON, "chat")
	if err != nil || chat.InputTokens == nil || chat.CachedTokens == nil || *chat.CachedTokens != 0 {
		t.Fatalf("chat=%+v err=%v", chat, err)
	}
	responsesJSON := []byte(`{"id":"resp_1","model":"gpt-4o-2024-08-06","status":"completed","output_text":"OK","usage":{"input_tokens":2048,"input_tokens_details":{"cached_tokens":1024},"output_tokens":1}}`)
	responses, err := parseAccountCacheProbeUsageForProtocol(responsesJSON, "responses")
	if err != nil || responses.CachedTokens == nil || *responses.CachedTokens != 1024 {
		t.Fatalf("responses=%+v err=%v", responses, err)
	}
	autoResponses, err := parseAccountCacheProbeUsage(responsesJSON)
	if err != nil || autoResponses.CachedTokens == nil || *autoResponses.CachedTokens != 1024 {
		t.Fatalf("auto responses=%+v err=%v", autoResponses, err)
	}
	chatSSE := []byte("event: message\ndata: {\"id\":\"chatcmpl_2\",\"model\":\"gpt-4o-2024-08-06\",\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chatcmpl_2\",\"model\":\"gpt-4o-2024-08-06\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":2048,\"prompt_tokens_details\":{\"cached_tokens\":512},\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")
	streamedChat, err := parseAccountCacheProbeUsageForProtocol(chatSSE, "chat")
	if err != nil || streamedChat.CachedTokens == nil || *streamedChat.CachedTokens != 512 {
		t.Fatalf("chat SSE=%+v err=%v", streamedChat, err)
	}
	responsesSSE := []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"model\":\"gpt-4o-2024-08-06\",\"status\":\"completed\",\"output_text\":\"OK\",\"usage\":{\"input_tokens\":2048,\"input_tokens_details\":{\"cached_tokens\":256},\"output_tokens\":1}}}\n\n")
	streamedResponses, err := parseAccountCacheProbeUsageForProtocol(responsesSSE, "responses")
	if err != nil || streamedResponses.CachedTokens == nil || *streamedResponses.CachedTokens != 256 {
		t.Fatalf("responses SSE=%+v err=%v", streamedResponses, err)
	}
}

func TestAccountCacheProbeRejectsIncompleteAndInvalidUsage(t *testing.T) {
	incomplete := []byte(`{"id":"chatcmpl_1","model":"gpt-4o","choices":[{"message":{"content":"OK"},"finish_reason":"length"}]}`)
	if _, err := parseAccountCacheProbeUsageForProtocol(incomplete, "chat"); !errors.Is(err, errAccountCacheProbeTruncated) {
		t.Fatalf("incomplete err=%v", err)
	}
	invalid := []byte(`{"id":"chatcmpl_1","model":"gpt-4o","choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2048,"prompt_tokens_details":{"cached_tokens":"zero"}}}`)
	if _, err := parseAccountCacheProbeUsageForProtocol(invalid, "chat"); !errors.Is(err, errAccountCacheProbeInvalidUsage) {
		t.Fatalf("invalid usage err=%v", err)
	}
	missingDone := []byte("data: {\"model\":\"gpt-4o\",\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n")
	if _, err := parseAccountCacheProbeUsageForProtocol(missingDone, "chat"); !errors.Is(err, errAccountCacheProbeIncomplete) {
		t.Fatalf("missing done err=%v", err)
	}
}
