package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
)

func TestRelayAccountCacheRouteIsAdminOnlyAndNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRelayStations(r.Group("/api"), &Deps{})
	for _, route := range r.Routes() {
		if route.Method == http.MethodPost && route.Path == "/api/relay-stations/:id/accounts/:external_id/cache-test" {
			goto found
		}
	}
	t.Fatal("cache-test route was not registered")
found:
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/api/public/relay-stations/1/accounts/11/cache-test", strings.NewReader(`{"model":"gpt-4o","protocol":"auto","mode":"direct_upstream","confirm":true}`)))
		if w.Code != http.StatusNotFound {
			t.Fatalf("public method=%s status=%d", method, w.Code)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/11/cache-test", strings.NewReader(`{"model":"gpt-4o","protocol":"auto","mode":"direct_upstream","confirm":true}`))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("nil service status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
	}
}

func TestRelayAccountCacheRejectsNonStrictBodiesBeforeService(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRelayStations(r.Group("/api"), &Deps{Relay: &relay.Service{}})
	bodies := []string{
		`null`,
		`[]`,
		`{}`,
		`{"model":"gpt-4o","protocol":"auto","confirm":true}`,
		`{"model":"gpt-4o","protocol":"auto","mode":null,"confirm":true}`,
		`{"model":"gpt-4o","protocol":"auto","mode":"direct_upstream","confirm":true,"secret":"must-not-echo"}`,
		`{"model":"gpt-4o","protocol":"auto","mode":"direct_upstream","confirm":true,"mode":"direct_upstream"}`,
		`{"model":"gpt-4o","protocol":"auto","mode":"direct_upstream","confirm":true} {}`,
		`{"model":"gpt-4o","protocol":"unknown","mode":"direct_upstream","confirm":true}`,
	}
	for _, body := range bodies {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/11/cache-test", strings.NewReader(body))
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "must-not-echo") {
			t.Errorf("body=%s status=%d headers=%v response=%s", body, w.Code, w.Header(), w.Body.String())
		}
	}
}
