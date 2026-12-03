package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
)

// Preserve an upstream quota response for admin metadata readers rather than
// presenting every upstream failure as a gateway outage. Use only the safe
// typed error; wrapped errors may contain unrelated implementation details.
func failRelayAdminRead(c *gin.Context, err error) {
	var limited *relay.UpstreamRateLimitError
	if errors.As(err, &limited) {
		c.Header("Retry-After", strconv.Itoa(limited.RetryAfterSeconds()))
		fail(c, http.StatusTooManyRequests, limited)
		return
	}
	fail(c, http.StatusBadGateway, err)
}
