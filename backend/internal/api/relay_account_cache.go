package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
)

type relayAccountCacheTestInput struct {
	Model    string `json:"model"`
	Protocol string `json:"protocol"`
	Mode     string `json:"mode"`
	Confirm  bool   `json:"confirm"`
	Rounds   *int   `json:"rounds"`
}

func relayStationAccountCacheTest(c *gin.Context, d *Deps) {
	// This endpoint causes paid direct-upstream traffic. Never allow browser or
	// intermediary caches to retain its credentials-adjacent result.
	c.Header("Cache-Control", "no-store")
	stationID, err := uintParam(c, "id")
	if err != nil {
		fail(c, http.StatusBadRequest, errors.New("中转站 ID 无效"))
		return
	}
	accountID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || accountID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("账号 ID 无效"))
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, accountCacheRequestBodyLimit+1))
	if err != nil || len(body) > accountCacheRequestBodyLimit {
		fail(c, http.StatusBadRequest, errors.New("缓存测试参数无效"))
		return
	}
	var in relayAccountCacheTestInput
	if err := decodeDegradationObject(bytes.NewReader(body), &in); err != nil {
		fail(c, http.StatusBadRequest, errors.New("缓存测试参数无效"))
		return
	}
	in.Model = strings.TrimSpace(in.Model)
	in.Protocol = strings.ToLower(strings.TrimSpace(in.Protocol))
	in.Mode = strings.ToLower(strings.TrimSpace(in.Mode))
	if !in.Confirm {
		fail(c, http.StatusBadRequest, errors.New("请先确认真实上游缓存测试及其费用说明"))
		return
	}
	if in.Mode != "direct_upstream" {
		fail(c, http.StatusBadRequest, errors.New("缓存测试必须明确指定 direct_upstream 模式"))
		return
	}
	if in.Model == "" || len(in.Model) > 256 {
		fail(c, http.StatusBadRequest, errors.New("请选择有效的测试模型"))
		return
	}
	if in.Protocol != "" && in.Protocol != "auto" && in.Protocol != "chat" && in.Protocol != "responses" && in.Protocol != "anthropic" {
		fail(c, http.StatusBadRequest, errors.New("缓存测试协议无效"))
		return
	}
	rounds := 3
	if in.Rounds != nil {
		rounds = *in.Rounds
	}
	if rounds < 3 || rounds > 5 {
		fail(c, http.StatusBadRequest, errors.New("缓存测试对话轮数必须为 3 至 5 轮"))
		return
	}
	if d == nil || d.Relay == nil {
		fail(c, http.StatusServiceUnavailable, errors.New("中转站服务不可用"))
		return
	}
	result, err := d.Relay.RunAccountCacheProbe(c.Request.Context(), stationID, accountID, in.Model, in.Protocol, rounds)
	if err != nil {
		status := http.StatusBadGateway
		message := errors.New("缓存测试执行失败，请稍后重试")
		switch {
		case errors.Is(err, relay.ErrAccountCacheProbeBusy):
			status = http.StatusConflict
			message = relay.ErrAccountCacheProbeBusy
		case errors.Is(err, relay.ErrAccountCacheUnsupportedAccount):
			status = http.StatusUnprocessableEntity
			message = relay.ErrAccountCacheUnsupportedAccount
		}
		fail(c, status, message)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

const accountCacheRequestBodyLimit = 16 * 1024
