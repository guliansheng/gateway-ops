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

// The next paid request must not start merely because the prior headers or
// first output bytes arrived. Observe EOF on every full response body.
type conversationEOFBody struct {
	io.ReadCloser
	complete *atomic.Bool
}

func (b *conversationEOFBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.complete.Store(true)
	}
	return n, err
}

func conversationWireText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		t.Fatalf("invalid message text blocks: %s", raw)
	}
	var result strings.Builder
	for _, block := range blocks {
		result.WriteString(block.Text)
	}
	return result.String()
}

func TestAccountCacheConversationWaitsForFullBodyAndReplaysActualReply(t *testing.T) {
	for _, protocol := range []string{"chat", "responses", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			paid := 0
			prefix := ""
			platform := "openai"
			if protocol == "anthropic" {
				platform = "anthropic"
			}
			var priorComplete atomic.Bool
			priorComplete.Store(true)
			s := newAccountCacheIntegrationService(t, 3, func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/v1/admin/accounts/11":
					return 200, accountCacheIntegrationAccount(platform)
				case "/api/v1/admin/accounts/11/models":
					return 200, `{"code":0,"data":["candidate"]}`
				case "/v1/messages", "/v1/responses", "/v1/chat/completions":
					paid++
					var body struct {
						Messages []struct {
							Role    string          `json:"role"`
							Content json.RawMessage `json:"content"`
						} `json:"messages"`
						Input []struct {
							Role    string          `json:"role"`
							Content json.RawMessage `json:"content"`
						} `json:"input"`
						System []struct {
							Text string `json:"text"`
						} `json:"system"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					messages := body.Messages
					if protocol == "responses" {
						messages = body.Input
					}
					base := 2
					currentPrefix := ""
					if protocol == "anthropic" {
						base = 1
						if len(body.System) != 1 {
							t.Fatalf("missing native Claude system block: %+v", body.System)
						}
						currentPrefix = body.System[0].Text
					} else if len(messages) > 0 {
						currentPrefix = conversationWireText(t, messages[0].Content)
					}
					if paid == 1 {
						prefix = currentPrefix
					}
					if currentPrefix == "" || currentPrefix != prefix {
						t.Fatal("conversation lost its stable prefix")
					}
					if len(messages) != base+2*(paid-1) {
						t.Fatalf("round %d did not carry complete history: %+v", paid, messages)
					}
					if paid > 1 {
						previous := messages[len(messages)-2]
						if previous.Role != "assistant" || conversationWireText(t, previous.Content) != fmt.Sprintf("actual-complete-reply-%d", paid-1) {
							t.Fatalf("round %d did not replay real assistant output: %+v", paid, previous)
						}
						if messages[len(messages)-1].Role != "user" || conversationWireText(t, messages[len(messages)-1].Content) == conversationWireText(t, messages[base-1].Content) {
							t.Fatal("next round did not append a new follow-up")
						}
					}
					text := fmt.Sprintf("actual-complete-reply-%d", paid)
					if protocol == "anthropic" {
						return 200, fmt.Sprintf(`{"id":"msg_%d","type":"message","role":"assistant","model":"resolved","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":8,"cache_read_input_tokens":8192,"cache_creation_input_tokens":0,"output_tokens":8}}`, paid, text)
					}
					if protocol == "responses" {
						return 200, fmt.Sprintf(`{"id":"resp_%d","model":"resolved","status":"completed","output":[{"type":"message","status":"completed","content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":8192,"input_tokens_details":{"cached_tokens":4096},"output_tokens":8}}`, paid, text)
					}
					return 200, fmt.Sprintf(`{"id":"chat_%d","model":"resolved","choices":[{"message":{"content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":8192,"prompt_tokens_details":{"cached_tokens":4096},"completion_tokens":8}}`, paid, text)
				default:
					t.Fatalf("unexpected request: %s", r.URL.Path)
					return 404, "{}"
				}
			})
			baseTransport := s.client.Transport
			s.client.Transport = accountCacheIntegrationTransport(func(r *http.Request) (*http.Response, error) {
				paidCall := strings.HasPrefix(r.URL.Path, "/v1/")
				if paidCall {
					if !priorComplete.Load() {
						t.Error("next round started before the previous response body reached EOF")
					}
					priorComplete.Store(false)
				}
				response, err := baseTransport.RoundTrip(r)
				if err == nil && paidCall {
					response.Body = &conversationEOFBody{ReadCloser: response.Body, complete: &priorComplete}
				}
				return response, err
			})
			result, err := s.RunAccountCacheProbe(context.Background(), 1, 11, "candidate", protocol, 3)
			if err != nil || paid != 3 || len(result.Calls) != 3 || !priorComplete.Load() {
				t.Fatalf("conversation did not complete: paid=%d result=%+v err=%v", paid, result, err)
			}
			raw, err := json.Marshal(result)
			if err != nil || strings.Contains(string(raw), "actual-complete-reply") {
				t.Fatal("reply content leaked into serializable metadata")
			}
		})
	}
}
