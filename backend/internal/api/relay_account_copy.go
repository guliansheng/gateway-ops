package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
)

const accountCopyRequestBodyLimit = 16 * 1024

func copyRelayStationAccounts(c *gin.Context, d *Deps) {
	c.Header("Cache-Control", "no-store")
	stationID, err := uintParam(c, "id")
	if err != nil || stationID == 0 {
		fail(c, http.StatusBadRequest, relay.ErrInvalidCopyAccountsInput)
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, accountCopyRequestBodyLimit+1))
	if err != nil || len(body) > accountCopyRequestBodyLimit {
		fail(c, http.StatusBadRequest, relay.ErrInvalidCopyAccountsInput)
		return
	}
	var in relay.CopyAccountsInput
	if decodeDegradationObject(bytes.NewReader(body), &in) != nil || in.Validate(stationID) != nil {
		fail(c, http.StatusBadRequest, relay.ErrInvalidCopyAccountsInput)
		return
	}
	if d == nil || d.Relay == nil {
		fail(c, http.StatusServiceUnavailable, relay.ErrAccountCopyUnavailable)
		return
	}
	result, err := d.Relay.CopyAccounts(c.Request.Context(), stationID, in)
	if err != nil {
		status := http.StatusBadGateway
		message := relay.ErrAccountCopyUnavailable
		if errors.Is(err, relay.ErrInvalidCopyAccountsInput) {
			status = http.StatusBadRequest
			message = relay.ErrInvalidCopyAccountsInput
		} else if errors.Is(err, relay.ErrAccountCopyUnavailable) {
			status = http.StatusServiceUnavailable
		}
		fail(c, status, message)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}
