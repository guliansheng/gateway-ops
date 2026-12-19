package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/relay"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/gorm"
)

const maxDistillationAPIRequestBytes = 32 * 1024

func relayStationDistillationConfig(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil || stationID == 0 {
		fail(c, http.StatusBadRequest, errors.New("中转站 ID 无效"))
		return
	}
	view, err := d.Relay.DistillationConfig(c.Request.Context(), stationID)
	if err != nil {
		failDistillation(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": view})
}

func updateRelayStationDistillationConfig(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil || stationID == 0 {
		fail(c, http.StatusBadRequest, errors.New("中转站 ID 无效"))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDistillationAPIRequestBytes)
	var config relay.DistillationConfig
	if err := decodeDegradationObject(c.Request.Body, &config); err != nil {
		fail(c, http.StatusBadRequest, errors.New("观察配置必须是有效对象，且不能包含 null、未知字段或尾随内容"))
		return
	}
	view, err := d.Relay.SaveDistillationConfig(c.Request.Context(), stationID, config)
	if err != nil {
		failDistillation(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": view})
}

func relayStationDistillationObservations(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil || stationID == 0 {
		fail(c, http.StatusBadRequest, errors.New("中转站 ID 无效"))
		return
	}
	groupID := int64(0)
	if raw := c.Query("group_id"); raw != "" {
		groupID, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || groupID <= 0 {
			fail(c, http.StatusBadRequest, errors.New("group_id 必须是正整数"))
			return
		}
	}
	limit := 100
	if raw := c.Query("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			fail(c, http.StatusBadRequest, errors.New("limit 必须在 1 到 100 之间"))
			return
		}
	}
	view, err := d.Relay.DistillationObservations(c.Request.Context(), stationID, groupID, limit)
	if err != nil {
		failDistillation(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": view})
}

func scanRelayStationDistillation(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil || stationID == 0 {
		fail(c, http.StatusBadRequest, errors.New("中转站 ID 无效"))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	if err := decodeDegradationObject(c.Request.Body, &struct{}{}); err != nil && !errors.Is(err, io.EOF) {
		fail(c, http.StatusBadRequest, errors.New("观察请求体必须是空对象"))
		return
	}
	result, err := d.Relay.ScanDistillation(c.Request.Context(), stationID)
	if err != nil {
		// Never return upstream error bodies, URLs, or credential-bearing details.
		fail(c, http.StatusBadGateway, errors.New("观察任务未能完成；请稍后重试"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}

type distillationReviewInput struct {
	Status         string `json:"status"`
	ExpectedStatus string `json:"expected_status"`
}

func reviewRelayStationDistillation(c *gin.Context, d *Deps) {
	stationID, err := uintParam(c, "id")
	if err != nil || stationID == 0 {
		fail(c, http.StatusBadRequest, errors.New("中转站 ID 无效"))
		return
	}
	observationID, err := uintParam(c, "observation_id")
	if err != nil || observationID == 0 {
		fail(c, http.StatusBadRequest, errors.New("观察记录 ID 无效"))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024)
	var input distillationReviewInput
	if err := decodeDegradationObject(c.Request.Body, &input); err != nil || input.ExpectedStatus != "pending" {
		fail(c, http.StatusBadRequest, errors.New("复核请求必须包含 status 和 expected_status=pending"))
		return
	}
	item, err := d.Relay.ReviewDistillationObservation(c.Request.Context(), stationID, observationID, strings.TrimSpace(input.Status))
	if err != nil {
		failDistillation(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"item": item}})
}

func failDistillation(c *gin.Context, err error) {
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, http.StatusNotFound, errors.New("中转站或观察记录不存在"))
	case errors.Is(err, storage.ErrDistillationChanged), errors.Is(err, storage.ErrDistillationReviewConflict):
		fail(c, http.StatusConflict, err)
	default:
		// Validation errors are local; upstream/database errors stay generic.
		message := err.Error()
		if strings.Contains(message, "蒸馏观察") || strings.Contains(message, "中转站") || strings.Contains(message, "limit") {
			fail(c, http.StatusBadRequest, err)
			return
		}
		fail(c, http.StatusInternalServerError, errors.New("观察功能操作失败，请稍后重试"))
	}
}
