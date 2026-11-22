package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRelayAccountCacheConversationRoundsStrict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRelayStations(r.Group("/api"), &Deps{})
	for _, rounds := range []string{"3", "4", "5"} {
		body := fmt.Sprintf(`{"model":"claude-sonnet-4-5","protocol":"anthropic","mode":"direct_upstream","confirm":true,"rounds":%s}`, rounds)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/11/cache-test", strings.NewReader(body)))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("valid rounds=%s must reach nil-service boundary without paid traffic: status=%d body=%s", rounds, w.Code, w.Body.String())
		}
	}
	for _, rounds := range []string{"0", "2", "6", "-1", "3.5", `"5"`, "null"} {
		body := fmt.Sprintf(`{"model":"candidate","protocol":"auto","mode":"direct_upstream","confirm":true,"rounds":%s}`, rounds)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/11/cache-test", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("invalid rounds=%s accepted: status=%d body=%s", rounds, w.Code, w.Body.String())
		}
	}
}

func TestNewAccountTestsClaudeConversationTemplate(t *testing.T) {
	base := newAccountTestsJSON(false, true)
	legacy, err := decodeNewAccountTests(strings.NewReader(base))
	if err != nil || legacy.Cache.Rounds != 3 {
		t.Fatalf("legacy cache template must default to three rounds: %+v %v", legacy.Cache, err)
	}
	for _, rounds := range []int{3, 4, 5} {
		body := strings.Replace(base, `"protocol":"auto"`, fmt.Sprintf(`"protocol":"anthropic","rounds":%d`, rounds), 1)
		config, err := decodeNewAccountTests(strings.NewReader(body))
		if err != nil || config.Cache.Rounds != rounds || config.Cache.Protocol != "anthropic" {
			t.Fatalf("Claude round template rejected: %+v %v", config.Cache, err)
		}
	}
	for _, rounds := range []string{"0", "2", "6", "-1", "4.2", `"4"`, "null", "3,\"rounds\":5"} {
		body := strings.Replace(base, `"protocol":"auto"`, `"protocol":"anthropic","rounds":`+rounds, 1)
		if _, err := decodeNewAccountTests(strings.NewReader(body)); err == nil {
			t.Fatalf("invalid cache rounds accepted: %s", body)
		}
	}
}
