package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
)

func TestFailRelayAdminReadPreservesWrappedRateLimitSafely(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/fixture", nil)
	const privateDetail = "https://upstream.invalid/private?api_key=do-not-leak"
	cause := fmt.Errorf("%s: %w", privateDetail, &relay.UpstreamRateLimitError{RetryAfter: 1501 * time.Millisecond})
	failRelayAdminRead(c, cause)

	var limited *relay.UpstreamRateLimitError
	var status interface{ Unwrap() error }
	if !errors.As(cause, &limited) || limited.RetryAfterSeconds() != 2 || !errors.As(cause, &status) {
		t.Fatalf("wrapped error lost typed quota cause: %v", cause)
	}
	if got := w.Code; got != http.StatusTooManyRequests {
		t.Fatalf("status=%d, want 429; body=%s", got, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After=%q, want ceil-seconds 2", got)
	}
	if strings.Contains(w.Body.String(), privateDetail) || !strings.Contains(w.Body.String(), "429") {
		t.Fatalf("unsafe or incomplete response: %s", w.Body.String())
	}
}

func TestFailRelayAdminReadMapsOtherFailuresToBadGateway(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, err := range []error{
		errors.New("HTTP 502"),
		fmt.Errorf("wrapped: %w", errors.New("malformed upstream response")),
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/fixture", nil)
		failRelayAdminRead(c, err)
		if w.Code != http.StatusBadGateway {
			t.Errorf("error %v status=%d, want 502", err, w.Code)
		}
		if got := w.Header().Get("Retry-After"); got != "" {
			t.Errorf("non-429 error %v has Retry-After=%q", err, got)
		}
	}
}
