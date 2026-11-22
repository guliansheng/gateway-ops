package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"strings"
)

// riskActionTargetValid checks the current target, not a registration subject.
// Unknown roles and unsafe IDs fail closed instead of being treated as users.
func riskActionTargetValid(user remoteUser) bool {
	return user.ID > 0 && user.ID <= userRiskMaxWhitelistUserID &&
		strings.EqualFold(strings.TrimSpace(user.Role), "user") &&
		strings.EqualFold(strings.TrimSpace(user.Status), "active") && user.DeletedAt == nil
}

func riskActionUserIDsValid(users []remoteUser) bool {
	seen := make(map[int64]bool, len(users))
	for _, user := range users {
		if user.ID <= 0 || user.ID > userRiskMaxWhitelistUserID || seen[user.ID] {
			return false
		}
		seen[user.ID] = true
	}
	return true
}

// evaluateUserRiskForAction scores only the independently supported rule.
// The candidate listing uses it to shortlist accounts; the action and its
// history use a fresh same-station user read. The function takes no audit,
// usage, cache, observation score, or association input.
func evaluateUserRiskForAction(user remoteUser, config UserRiskConfig) UserRiskReason {
	weight := config.SuspiciousEmailWeight
	if !config.Enabled || !riskActionTargetValid(user) || weight <= 0 || weight > userRiskMaxWeight || !suspiciousEmail(user.Email) {
		return UserRiskReason{}
	}
	email := strings.TrimSpace(user.Email)
	address, err := mail.ParseAddress(email)
	if err != nil || address.Name != "" || address.Address != email {
		return UserRiskReason{}
	}
	return UserRiskReason{
		Key: "suspicious_email", Label: "邮箱格式规则命中", Condition: suspiciousEmailFormatCondition,
		Observed: 1, ObservedValue: "命中（1）", Threshold: 1, BaseScore: weight, Score: weight,
		Calculation: fmt.Sprintf("命中 + %d 分", weight),
	}
}

func (s *Service) riskActionRequest(ctx context.Context, method, endpoint, apiKey string, body io.Reader) (json.RawMessage, error) {
	if ctx.Err() != nil {
		return nil, errRiskDataIncomplete
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, errRiskDataIncomplete
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", apiKey)
	if method == http.MethodGet {
		req.Header.Set("Cache-Control", "no-cache")
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, errRiskDataIncomplete
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errRiskDataIncomplete
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteJSONResponseBytes+1))
	if err != nil || len(payload) > maxRemoteJSONResponseBytes {
		return nil, errRiskDataIncomplete
	}
	envelope, valid := associationObjectFields(payload, []string{"code", "message", "data"})
	var code *int
	if !valid || json.Unmarshal(envelope["code"], &code) != nil || code == nil || *code != 0 {
		return nil, errRiskDataIncomplete
	}
	return envelope["data"], nil
}

func riskActionUserEndpoint(baseURL string, userID int64) string {
	return fmt.Sprintf("%s/api/v1/admin/users/%d", strings.TrimRight(baseURL, "/"), userID)
}

// fetchRiskActionUser reads the existing authenticated same-station user-ID
// endpoint (also used by UserBalanceHistory), with no historical/cache fallback.
// Canonical required fields and exact returned ID prevent missing/ambiguous JSON
// from silently supplying a target or bypassing the role/status guards.
func (s *Service) fetchRiskActionUser(ctx context.Context, baseURL, apiKey string, userID int64) (remoteUser, error) {
	if userID <= 0 || userID > userRiskMaxWhitelistUserID || ctx.Err() != nil {
		return remoteUser{}, errRiskDataIncomplete
	}
	raw, err := s.riskActionRequest(ctx, http.MethodGet, riskActionUserEndpoint(baseURL, userID), apiKey, nil)
	if err != nil {
		return remoteUser{}, err
	}
	fields, valid := associationObjectFields(raw, []string{"id", "email", "username", "role", "status", "deleted_at"})
	// The response must distinguish an unknown deletion state from an explicit null.
	if _, present := fields["deleted_at"]; !valid || !present {
		return remoteUser{}, errRiskDataIncomplete
	}
	for _, key := range []string{"id", "email", "role", "status"} {
		value, exists := fields[key]
		if !exists || strings.TrimSpace(string(value)) == "null" {
			return remoteUser{}, errRiskDataIncomplete
		}
	}
	var user remoteUser
	if err := json.Unmarshal(raw, &user); err != nil || user.ID != userID || strings.TrimSpace(user.Role) == "" || strings.TrimSpace(user.Status) == "" || ctx.Err() != nil {
		return remoteUser{}, errRiskDataIncomplete
	}
	return user, nil
}
