package relay

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccountCacheProbeRedactsKnownSecretsAndRejectsLongIdentifiers(t *testing.T) {
	secret := "sk-test-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-request-id", "request-"+secret)
		fmt.Fprintf(w, "%s", `{"id":"`+secret+`","model":"model-`+secret+`","choices":[{"message":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2048,"prompt_tokens_details":{"cached_tokens":0},"completion_tokens":1}}`)
	}))
	defer server.Close()
	call := accountCacheProbeCall(nil, &Service{client: server.Client()}, server.URL, "upstream", "chat", "gpt-4o", "prefix", 1, []string{secret})
	if call.Error != "" || call.ActualModel != "" || call.RequestID != "" {
		t.Fatalf("secret reflected in result: %+v", call)
	}
	if got := safeAccountCacheIdentifier(strings.Repeat("a", 129)); got != "" {
		t.Fatalf("long identifier was accepted: %q", got)
	}
}
