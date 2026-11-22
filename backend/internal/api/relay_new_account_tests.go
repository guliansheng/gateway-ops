package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/guliansheng/gateway-ops/internal/storage"
	"gorm.io/gorm"
)

func newAccountTestsStation(c *gin.Context, d *Deps) (uint, bool) {
	c.Header("Cache-Control", "no-store")
	id, err := uintParam(c, "id")
	if err != nil || id == 0 {
		fail(c, http.StatusBadRequest, errors.New("中转站 ID 无效"))
		return 0, false
	}
	if d == nil || d.Relay == nil {
		fail(c, http.StatusServiceUnavailable, errors.New("中转站服务不可用"))
		return 0, false
	}
	return id, true
}
func failNewAccountTests(c *gin.Context, err error) {
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		fail(c, http.StatusNotFound, errors.New("中转站不存在"))
	case errors.Is(err, storage.ErrInvalidNewAccountTests):
		fail(c, http.StatusBadRequest, err)
	default:
		fail(c, http.StatusInternalServerError, errors.New("读取或保存自动测试配置失败"))
	}
}
func relayStationNewAccountTests(c *gin.Context, d *Deps) {
	stationID, ok := newAccountTestsStation(c, d)
	if !ok {
		return
	}
	config, err := d.Relay.NewAccountTestsConfig(c.Request.Context(), stationID)
	if err != nil {
		failNewAccountTests(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": config})
}

func relayStationNewAccountTestsStatus(c *gin.Context, d *Deps) {
	stationID, ok := newAccountTestsStation(c, d)
	if !ok {
		return
	}
	status, err := d.Relay.NewAccountTestsStatus(c.Request.Context(), stationID)
	if err != nil {
		fail(c, http.StatusInternalServerError, errors.New("读取自动测试状态失败"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": status})
}

// Validate every object level before typed decoding: maps otherwise silently
// accept duplicate keys/null values, including duplicate profile selections.
func strictNewAccountJSON(decoder *json.Decoder, depth int) error {
	if depth > 8 {
		return storage.ErrInvalidNewAccountTests
	}
	token, err := decoder.Token()
	if err != nil || token == nil {
		return storage.ErrInvalidNewAccountTests
	}
	if delimiter, ok := token.(json.Delim); ok {
		if delimiter != '{' {
			return storage.ErrInvalidNewAccountTests
		}
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] || name != strings.ToLower(name) {
				return storage.ErrInvalidNewAccountTests
			}
			seen[name] = true
			if err := strictNewAccountJSON(decoder, depth+1); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim('}') {
			return storage.ErrInvalidNewAccountTests
		}
	}
	return nil
}

func exactNewAccountFields(fields map[string]json.RawMessage, allowed ...string) bool {
	for key := range fields {
		found := false
		for _, name := range allowed {
			if key == name {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func validateNewAccountTemplateRanges(fields map[string]json.RawMessage) error {
	var degradation map[string]json.RawMessage
	if raw, ok := fields["degradation"]; ok {
		if err := json.Unmarshal(raw, &degradation); err != nil || !exactNewAccountFields(degradation, "enabled", "method", "model", "judge_model", "effort", "pelican_interval_minutes", "candy_interval_minutes", "history_limit", "disable_on_degraded", "protocol") {
			return storage.ErrInvalidNewAccountTests
		}
		for key, bounds := range map[string][2]int{"pelican_interval_minutes": {5, 1440}, "candy_interval_minutes": {5, 1440}, "history_limit": {1, 1000}} {
			if raw, ok := degradation[key]; ok {
				var value int
				if json.Unmarshal(raw, &value) != nil || value < bounds[0] || value > bounds[1] {
					return storage.ErrInvalidNewAccountTests
				}
			}
		}
	}
	var cache map[string]json.RawMessage
	if raw, ok := fields["cache"]; ok {
		if err := json.Unmarshal(raw, &cache); err != nil || !exactNewAccountFields(cache, "model", "protocol", "rounds") {
			return storage.ErrInvalidNewAccountTests
		}
		if raw, ok := cache["rounds"]; ok {
			var rounds int
			if json.Unmarshal(raw, &rounds) != nil || rounds < 3 || rounds > 5 {
				return storage.ErrInvalidNewAccountTests
			}
		}
	}
	return nil
}

func decodeNewAccountTests(body io.Reader) (storage.NewAccountTestsConfig, error) {
	c := storage.DefaultNewAccountTestsConfig()
	c.Profiles = nil // Omitted means legacy; default map must not hide migration.
	raw, err := io.ReadAll(io.LimitReader(body, 16*1024+1))
	invalid := func() (storage.NewAccountTestsConfig, error) { return c, storage.ErrInvalidNewAccountTests }
	if err != nil || len(raw) > 16*1024 || !utf8.Valid(raw) {
		return invalid()
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if strictNewAccountJSON(decoder, 0) != nil {
		return invalid()
	}
	if _, err := decoder.Token(); err != io.EOF {
		return invalid()
	}
	if err := decodeDegradationObject(bytes.NewReader(raw), &c); err != nil {
		return invalid()
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || !exactNewAccountFields(fields, "degradation_enabled", "cache_enabled", "degradation", "cache", "profiles") {
		return invalid()
	}
	for _, key := range []string{"degradation_enabled", "cache_enabled"} {
		if _, ok := fields[key]; !ok {
			return invalid()
		}
	}
	if validateNewAccountTemplateRanges(fields) != nil {
		return invalid()
	}
	if profiles, explicit := fields["profiles"]; explicit {
		var values map[string]map[string]json.RawMessage
		if json.Unmarshal(profiles, &values) != nil {
			return invalid()
		}
		for key, profile := range values {
			if (key != "openai" && key != "anthropic") || !exactNewAccountFields(profile, "degradation_enabled", "cache_enabled", "degradation", "cache") {
				return invalid()
			}
			for _, name := range []string{"degradation_enabled", "cache_enabled", "degradation", "cache"} {
				if _, ok := profile[name]; !ok {
					return invalid()
				}
			}
			if validateNewAccountTemplateRanges(profile) != nil {
				return invalid()
			}
		}
	} else {
		for _, key := range []string{"degradation", "cache"} {
			if _, ok := fields[key]; !ok {
				return invalid()
			}
		}
	}
	return storage.NormalizeNewAccountTestsConfig(c)
}
func updateRelayStationNewAccountTests(c *gin.Context, d *Deps) {
	c.Header("Cache-Control", "no-store")
	// Decode before touching services so invalid requests never reach storage.
	config, err := decodeNewAccountTests(c.Request.Body)
	if err != nil {
		fail(c, http.StatusBadRequest, err)
		return
	}
	stationID, ok := newAccountTestsStation(c, d)
	if !ok {
		return
	}
	config, err = d.Relay.SaveNewAccountTestsConfig(c.Request.Context(), stationID, config)
	if err != nil {
		failNewAccountTests(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": config})
}
func relayStationAccountDegradationTestLatest(c *gin.Context, d *Deps) {
	stationID, ok := newAccountTestsStation(c, d)
	if !ok {
		return
	}
	accountID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || accountID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("账号 ID 无效"))
		return
	}
	result, err := d.Relay.LatestNewAccountDegradationResult(c.Request.Context(), stationID, accountID)
	if err != nil {
		failNewAccountTests(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}
func relayStationAccountCacheLatest(c *gin.Context, d *Deps) {
	stationID, ok := newAccountTestsStation(c, d)
	if !ok {
		return
	}
	accountID, err := strconv.ParseInt(c.Param("external_id"), 10, 64)
	if err != nil || accountID <= 0 {
		fail(c, http.StatusBadRequest, errors.New("账号 ID 无效"))
		return
	}
	result, err := d.Relay.LatestNewAccountCacheResult(c.Request.Context(), stationID, accountID)
	if err != nil {
		failNewAccountTests(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": result})
}
