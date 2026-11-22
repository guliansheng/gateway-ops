package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/auth"
)

func TestRelayAccountCacheRequiresManagementAuthentication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, err := auth.New("fixture-admin", "cache-auth-test-value", "cache-auth-test-signing-secret", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	access := Register(r, &Deps{Auth: svc})
	defer access.Close(context.Background())
	for _, authorization := range []string{"", "Bearer invalid-cache-test-token"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/relay-stations/1/accounts/11/cache-test", strings.NewReader(`{"model":"candidate","protocol":"chat","mode":"direct_upstream","confirm":true}`))
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated cache probe status=%d body=%s", w.Code, w.Body.String())
		}
	}
}
