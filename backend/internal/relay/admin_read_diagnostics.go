package relay

import (
	"log/slog"
	"net/url"
)

// SetAdminReadLogger is wired before collectors start. Only finite request
// classes and an opaque source reference are logged, never URLs, keys, query
// values, upstream bodies or raw errors.
func (s *Service) SetAdminReadLogger(log *slog.Logger) { s.adminReadLogger = log }

func adminReadRoute(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "other"
	}
	switch parsed.Path {
	case "/api/v1/admin/usage/stats":
		return "usage_stats"
	case "/api/v1/admin/usage":
		return "usage_logs"
	case "/api/v1/admin/ops/request-errors":
		return "request_errors"
	case "/api/v1/admin/accounts":
		return "accounts"
	case "/api/v1/admin/groups", "/api/v1/admin/groups/all":
		return "groups"
	case "/v1/models":
		return "models"
	default:
		return "other"
	}
}

func (s *Service) recordAdminReadRateLimit(endpoint, key, retryAfter, reader string) {
	alreadyCooling := s.monitorSourceCooldownRemaining(endpoint, key) > 0
	s.coolDownMonitorSource(endpoint, key, retryAfter)
	if s.adminReadLogger == nil || alreadyCooling {
		return
	}
	switch reader {
	case "financial", "monitor", "metadata", "pricing":
	default:
		reader = "other"
	}
	source := monitorSourceKey(endpoint, key)
	if len(source) > 12 {
		source = source[:12]
	}
	s.adminReadLogger.Warn("relay admin read rate limited",
		"source_ref", source, "reader", reader, "route", adminReadRoute(endpoint),
		"http_status", 429, "retry_after_ms", s.monitorSourceCooldownRemaining(endpoint, key).Milliseconds())
}
