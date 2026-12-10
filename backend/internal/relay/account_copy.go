package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

const (
	MaxCopyAccounts       = 100
	MaxCopyTargetStations = 10
	MaxAccountCopies      = 300
)

var (
	ErrInvalidCopyAccountsInput = errors.New("复制参数无效：请选择有效且不重复的账号和其他受管理中转站（最多 100 个账号、10 个目标、300 次复制）")
	ErrAccountCopyUnavailable   = errors.New("账号复制服务暂不可用")
	errCopyRequest              = errors.New("上游请求失败；复制请求不会自动重试")
	errCopyResponse             = errors.New("上游响应无效；复制请求不会自动重试")
)

type CopyAccountsInput struct {
	AccountIDs       []int64 `json:"account_ids"`
	TargetStationIDs []uint  `json:"target_station_ids"`
}

type CopyAccountResult struct {
	SourceAccountExternalID int64  `json:"source_account_external_id"`
	SourceAccountName       string `json:"source_account_name"`
	TargetStationID         uint   `json:"target_station_id"`
	TargetStationName       string `json:"target_station_name"`
	ExternalID              *int64 `json:"external_id,omitempty"`
	Success                 bool   `json:"success"`
	Error                   string `json:"error,omitempty"`
}

type CopyAccountsResult struct {
	Requested  int                 `json:"requested"`
	Succeeded  int                 `json:"succeeded"`
	Failed     int                 `json:"failed"`
	Results    []CopyAccountResult `json:"results"`
	SyncErrors []string            `json:"sync_errors,omitempty"`
}

func (in CopyAccountsInput) Validate(stationID uint) error {
	if stationID == 0 || len(in.AccountIDs) == 0 || len(in.AccountIDs) > MaxCopyAccounts || len(in.TargetStationIDs) == 0 || len(in.TargetStationIDs) > MaxCopyTargetStations || len(in.AccountIDs)*len(in.TargetStationIDs) > MaxAccountCopies {
		return ErrInvalidCopyAccountsInput
	}
	accounts := make(map[int64]bool, len(in.AccountIDs))
	for _, id := range in.AccountIDs {
		if id <= 0 || accounts[id] {
			return ErrInvalidCopyAccountsInput
		}
		accounts[id] = true
	}
	stations := make(map[uint]bool, len(in.TargetStationIDs))
	for _, id := range in.TargetStationIDs {
		if id == 0 || id == stationID || stations[id] {
			return ErrInvalidCopyAccountsInput
		}
		stations[id] = true
	}
	return nil
}

// copyAccountData intentionally models only portable fields accepted by
// Sub2API's data import. There are no group bindings or proxy/local IDs here.
// RawMessage keeps arbitrary provider credentials and large numeric values
// intact; these values are never included in results, errors, SQL, or logs.
type copyAccountData struct {
	Name               string                     `json:"name"`
	Notes              *string                    `json:"notes,omitempty"`
	Platform           string                     `json:"platform"`
	Type               string                     `json:"type"`
	Credentials        map[string]json.RawMessage `json:"credentials"`
	Extra              map[string]json.RawMessage `json:"extra,omitempty"`
	Concurrency        int                        `json:"concurrency"`
	Priority           int                        `json:"priority"`
	RateMultiplier     *float64                   `json:"rate_multiplier,omitempty"`
	ExpiresAt          *int64                     `json:"expires_at,omitempty"`
	AutoPauseOnExpired *bool                      `json:"auto_pause_on_expired,omitempty"`
}

type copyAccountPayload struct {
	Type       string            `json:"type"`
	Version    int               `json:"version"`
	ExportedAt string            `json:"exported_at"`
	Proxies    []any             `json:"proxies"`
	Accounts   []copyAccountData `json:"accounts"`
}

type copyStation struct {
	station storage.RelayStation
	baseURL string
	apiKey  string
}

// CopyAccounts copies each selected source/target pair exactly once. Validation
// of every managed station and selected snapshot ID precedes all remote writes.
// Per-pair failures, including ambiguous POST outcomes, remain visible, and each
// attempted target is refreshed once after all imports. Never retry this POST.
func (s *Service) CopyAccounts(ctx context.Context, stationID uint, in CopyAccountsInput) (CopyAccountsResult, error) {
	result := CopyAccountsResult{Results: []CopyAccountResult{}}
	if err := in.Validate(stationID); err != nil {
		return result, err
	}
	if s == nil || s.stations == nil || s.cipher == nil {
		return result, ErrAccountCopyUnavailable
	}
	ids := append([]uint{stationID}, in.TargetStationIDs...)
	stations, err := s.stations.AccountCopyStations(ctx, ids)
	if err != nil {
		return result, ErrAccountCopyUnavailable
	}
	byStation := make(map[uint]copyStation, len(stations))
	for _, station := range stations {
		if err := s.checkAccountFinancialSource(station); err != nil {
			return result, ErrAccountCopyUnavailable
		}
		baseURL, normalizeErr := normalizeBaseURL(station.BaseURL)
		if normalizeErr != nil || strings.TrimSpace(station.APIKeyCipher) == "" {
			return result, ErrInvalidCopyAccountsInput
		}
		apiKey, decryptErr := s.cipher.Decrypt(station.APIKeyCipher)
		if decryptErr != nil || strings.TrimSpace(apiKey) == "" {
			return result, ErrAccountCopyUnavailable
		}
		byStation[station.ID] = copyStation{station: station, baseURL: baseURL, apiKey: apiKey}
	}
	for _, id := range ids {
		if _, exists := byStation[id]; !exists {
			return result, ErrInvalidCopyAccountsInput
		}
	}
	accounts, err := s.stations.AccountCopySources(ctx, stationID, in.AccountIDs)
	if err != nil {
		return result, ErrAccountCopyUnavailable
	}
	byAccount := make(map[int64]storage.RelayAccount, len(accounts))
	for _, account := range accounts {
		byAccount[account.ExternalID] = account
	}
	for _, id := range in.AccountIDs {
		if _, exists := byAccount[id]; !exists {
			return result, ErrInvalidCopyAccountsInput
		}
	}

	// Bound the entire batch, including sequential imports and final refreshes.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	result.Requested = len(in.AccountIDs) * len(in.TargetStationIDs)
	attempted := make(map[uint]bool, len(in.TargetStationIDs))
	for _, accountID := range in.AccountIDs {
		local := byAccount[accountID]
		data, exportErr := s.exportCopyAccount(ctx, byStation[stationID], local)
		for _, targetID := range in.TargetStationIDs {
			target := byStation[targetID]
			item := CopyAccountResult{SourceAccountExternalID: accountID, SourceAccountName: local.Name, TargetStationID: targetID, TargetStationName: target.station.Name}
			pairErr := exportErr
			if pairErr == nil {
				attempted[targetID] = true
				pairErr = s.importCopyTargetAccount(ctx, target, data)
			}
			if pairErr == nil {
				item.Success = true
				result.Succeeded++
			} else {
				item.Error = pairErr.Error() // Only fixed internal errors reach here.
				result.Failed++
			}
			result.Results = append(result.Results, item)
		}
	}
	// A lost/invalid POST response does not prove that the import was rolled
	// back. Refresh even failed targets, using a short detached read budget if
	// the caller cancelled after sending credentials, without retrying writes.
	for _, targetID := range in.TargetStationIDs {
		if !attempted[targetID] {
			continue
		}
		syncCtx, syncCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		syncErr := s.syncAccountCopyTarget(syncCtx, byStation[targetID])
		syncCancel()
		if syncErr != nil {
			result.SyncErrors = append(result.SyncErrors, fmt.Sprintf("目标中转站 #%d 账号快照同步失败，请稍后刷新账号列表", targetID))
		}
	}
	return result, nil
}

func (s *Service) exportCopyAccount(ctx context.Context, source copyStation, local storage.RelayAccount) (copyAccountData, error) {
	var exported copyAccountData
	if !batchCloneAccountTypeAllowed(local.Type) {
		return exported, errors.New("仅支持复制非 OAuth 渠道账号")
	}
	unlock, err := s.lockStation(ctx, source.station.ID)
	if err != nil {
		return exported, ErrAccountCopyUnavailable
	}
	defer unlock()
	if err := s.checkCopyStation(ctx, source); err != nil {
		return exported, err
	}
	var detail remoteAccount
	path := "/api/v1/admin/accounts/" + strconv.FormatInt(local.ExternalID, 10)
	if err := s.accountCopyJSON(ctx, source, http.MethodGet, path, nil, &detail); err != nil {
		return exported, errors.New("读取源账号配置失败")
	}
	if detail.ID != local.ExternalID || detail.ParentAccountID != nil || !batchCloneAccountTypeAllowed(detail.Type) {
		return exported, errors.New("源账号已变化或不支持复制（OAuth、凭据影子账号不支持）")
	}
	var payload copyAccountPayload
	path = "/api/v1/admin/accounts/data?ids=" + strconv.FormatInt(local.ExternalID, 10) + "&include_proxies=false"
	if err := s.accountCopyJSON(ctx, source, http.MethodGet, path, nil, &payload); err != nil {
		return exported, errors.New("读取源账号完整凭据失败，请确认上游支持账号导出且管理密钥有权限")
	}
	if len(payload.Accounts) != 1 {
		return exported, errors.New("源账号导出结果不匹配")
	}
	exported = payload.Accounts[0]
	if exported.Name != detail.Name || exported.Platform != detail.Platform || exported.Type != detail.Type || len(exported.Credentials) == 0 {
		return copyAccountData{}, errors.New("源账号导出结果不匹配或缺少完整凭据")
	}
	// Only the export endpoint is trusted to supply unredacted credentials.
	// A redacted or incomplete API key must never create a broken copy.
	if exported.Type == "apikey" || exported.Type == "upstream" {
		var key string
		if raw, ok := exported.Credentials["api_key"]; !ok || json.Unmarshal(raw, &key) != nil || strings.TrimSpace(key) == "" || copySecretRedacted(key) {
			return copyAccountData{}, errors.New("源账号导出缺少完整 API 密钥")
		}
	}
	exported.Credentials = copyPortableMap(exported.Credentials, false)
	exported.Extra = copyPortableMap(exported.Extra, true)
	return exported, nil
}

func copySecretRedacted(value string) bool {
	v := strings.ToLower(strings.TrimSpace(value))
	return strings.Contains(v, "***") || strings.Contains(v, "•••") || v == "<redacted>" || v == "[redacted]" || v == "redacted"
}

// Import one target under the same lock order as endpoint edits and deletion.
// Never hold a source station gate while waiting for a target station gate.
func (s *Service) importCopyTargetAccount(ctx context.Context, target copyStation, account copyAccountData) error {
	probeUnlock, err := s.lockStationProbe(ctx, target.station.ID)
	if err != nil {
		return ErrAccountCopyUnavailable
	}
	defer probeUnlock()
	unlock, err := s.lockStation(ctx, target.station.ID)
	if err != nil {
		return ErrAccountCopyUnavailable
	}
	defer unlock()
	if err := s.checkCopyStation(ctx, target); err != nil {
		return err
	}
	return s.importCopyAccount(ctx, target, account)
}

// Caller holds this station's gate through the corresponding remote operation.
func (s *Service) checkCopyStation(ctx context.Context, captured copyStation) error {
	station, err := s.stations.FindByIDContext(ctx, captured.station.ID)
	if err != nil {
		return ErrAccountCopyUnavailable
	}
	source := accountFinancialSourceKey(station.BaseURL)
	if s.checkAccountFinancialSource(*station) != nil || source == "" || source != accountFinancialSourceKey(captured.baseURL) || station.APIKeyCipher != captured.station.APIKeyCipher {
		return ErrAccountCopyUnavailable
	}
	return nil
}

func (s *Service) importCopyAccount(ctx context.Context, target copyStation, account copyAccountData) error {
	payload := struct {
		Data                 copyAccountPayload `json:"data"`
		SkipDefaultGroupBind bool               `json:"skip_default_group_bind"`
	}{Data: copyAccountPayload{Type: "sub2api-data", Version: 1, ExportedAt: time.Now().UTC().Format(time.RFC3339), Proxies: []any{}, Accounts: []copyAccountData{account}}, SkipDefaultGroupBind: true}
	var response struct {
		AccountCreated int               `json:"account_created"`
		AccountFailed  int               `json:"account_failed"`
		Errors         []json.RawMessage `json:"errors"`
	}
	// Sub2API imports and exports through the same /accounts/data resource;
	// /accounts/import is not an import endpoint (it returns 404).
	if err := s.accountCopyJSON(ctx, target, http.MethodPost, "/api/v1/admin/accounts/data", payload, &response); err != nil {
		return errors.New("目标账号导入失败或结果未确认；未自动重试，请先刷新目标账号列表再决定是否重试")
	}
	if response.AccountCreated != 1 || response.AccountFailed != 0 || len(response.Errors) != 0 {
		return errors.New("目标账号导入未成功；请确认上游支持此账号类型及不绑定分组的导入接口")
	}
	return nil
}

// accountCopyJSON deliberately never returns remote errors, response messages,
// bodies, request URLs, credentials, or transport errors. Reject every redirect
// (including same-host redirects) so x-api-key and POST bodies cannot escape.
func (s *Service) accountCopyJSON(ctx context.Context, station copyStation, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return errCopyRequest
		}
		// Avoid bytes.Reader's implicit GetBody. The transport must not replay
		// a potentially committed import on connection failure or redirect.
		body = io.NopCloser(bytes.NewReader(encoded))
	}
	req, err := http.NewRequestWithContext(ctx, method, station.baseURL+path, body)
	if err != nil {
		return errCopyRequest
	}
	req.GetBody = nil
	req.Header.Set("x-api-key", station.apiKey)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := http.Client{Timeout: 30 * time.Second}
	if s.client != nil {
		client = *s.client
		if client.Timeout <= 0 || client.Timeout > 30*time.Second {
			client.Timeout = 30 * time.Second
		}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// A cookie jar is unrelated to station API keys and must not mutate from
	// source responses or add ambient credentials to target requests.
	client.Jar = nil
	resp, err := client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return errCopyRequest
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errCopyResponse
	}
	var envelope remoteEnvelope
	if decodeRemoteEnvelope(resp.Body, &envelope) != nil || envelope.Code != 0 || len(envelope.Data) == 0 || bytes.Equal(bytes.TrimSpace(envelope.Data), []byte("null")) {
		return errCopyResponse
	}
	if json.Unmarshal(envelope.Data, output) != nil {
		return errCopyResponse
	}
	return nil
}

// Strip station-local references recursively while retaining provider-specific
// portable settings, model mappings, headers, quotas and complete secret values.
func copyPortableMap(input map[string]json.RawMessage, extra bool) map[string]json.RawMessage {
	output := make(map[string]json.RawMessage, len(input))
	for key, value := range input {
		if copyLocalReference(key) || (extra && (copyTransientExtra(key) || key == "account_id" || key == "account_ids")) {
			continue
		}
		output[key] = copyPortableValue(value)
	}
	return output
}

func copyPortableValue(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return raw
	}
	if trimmed[0] == '{' {
		var object map[string]json.RawMessage
		if json.Unmarshal(trimmed, &object) == nil {
			encoded, _ := json.Marshal(copyPortableMap(object, false))
			return encoded
		}
	} else if trimmed[0] == '[' {
		var items []json.RawMessage
		if json.Unmarshal(trimmed, &items) == nil {
			for i := range items {
				items[i] = copyPortableValue(items[i])
			}
			encoded, _ := json.Marshal(items)
			return encoded
		}
	}
	return raw
}

func copyLocalReference(key string) bool {
	key = strings.ToLower(key)
	switch key {
	case "parent_account_id", "channel_id", "channel_ids", "station_id", "relay_station_id", "proxy", "proxy_id", "proxy_ids", "proxy_key", "proxy_fallback_origin_id", "groups", "group", "group_map", "group_mapping", "group_mappings", "account_groups":
		return true
	}
	return strings.HasPrefix(key, "group_") || strings.HasSuffix(key, "_group_id") || strings.HasSuffix(key, "_group_ids") || strings.HasSuffix(key, "_group_mapping") || strings.HasSuffix(key, "_group_mappings")
}

func copyTransientExtra(key string) bool {
	key = strings.ToLower(key)
	switch key {
	case "duplicate_operation_id", "upstream_billing_probe", "upstream_billing_group_sync_enabled", "crs_account_id", "crs_kind", "crs_synced_at", "quota_used", "quota_daily_used", "quota_weekly_used", "quota_daily_start", "quota_weekly_start", "quota_daily_reset_at", "quota_weekly_reset_at", "model_rate_limits", "session_window_utilization", "grok_usage_snapshot", "grok_billing_snapshot", "openai_responses_supported", "openai_compact_supported", "openai_compact_checked_at", "openai_compact_last_status", "openai_compact_last_error", "codex_fingerprint_seed", "upstream_model_metadata":
		return true
	}
	return strings.HasPrefix(key, "passive_usage_") || strings.HasPrefix(key, "codex_primary_") || strings.HasPrefix(key, "codex_secondary_") || strings.HasPrefix(key, "codex_5h_") || strings.HasPrefix(key, "codex_7d_") || key == "codex_usage_updated_at" || strings.HasPrefix(key, "ollama_cloud_usage_") || strings.HasPrefix(key, "opencode_go_usage_")
}

func (s *Service) syncAccountCopyTarget(ctx context.Context, target copyStation) error {
	probeUnlock, err := s.lockStationProbe(ctx, target.station.ID)
	if err != nil {
		return err
	}
	defer probeUnlock()
	unlock, err := s.lockStation(ctx, target.station.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.checkCopyStation(ctx, target); err != nil {
		return err
	}
	if err := s.observeStationFinancialBindings(ctx, target.station.ID); err != nil {
		return ErrAccountCopyUnavailable
	}
	accounts := make([]remoteAccount, 0)
	seen := make(map[int64]bool)
	const pageSize, maxPages = 100, 100
	complete := false
	for page := 1; page <= maxPages; page++ {
		var response struct {
			Items []remoteAccount `json:"items"`
			Page  int             `json:"page"`
			Pages int             `json:"pages"`
			Total *int            `json:"total"`
		}
		path := fmt.Sprintf("/api/v1/admin/accounts?page=%d&page_size=%d", page, pageSize)
		if err := s.accountCopyJSON(ctx, target, http.MethodGet, path, nil, &response); err != nil {
			return err
		}
		if response.Items == nil || (response.Page != 0 && response.Page != page) || response.Pages < 0 || len(response.Items) > pageSize || (response.Total != nil && *response.Total < 0) {
			return errCopyResponse
		}
		for _, account := range response.Items {
			if account.ID <= 0 || seen[account.ID] {
				return errCopyResponse
			}
			seen[account.ID] = true
			accounts = append(accounts, account)
		}
		if response.Pages > 0 {
			if response.Pages < page || response.Pages > maxPages {
				return errCopyResponse
			}
			if page == response.Pages {
				if response.Total != nil && len(accounts) != *response.Total {
					return errCopyResponse
				}
				complete = true
				break
			}
		} else if response.Total != nil {
			if len(accounts) > *response.Total {
				return errCopyResponse
			}
			if len(accounts) == *response.Total {
				complete = true
				break
			}
		} else if len(response.Items) < pageSize {
			complete = true
			break
		}
		if len(response.Items) == 0 {
			return errCopyResponse
		}
	}
	if !complete {
		return errCopyResponse
	}
	now := time.Now().UTC()
	local := make([]storage.RelayAccount, 0, len(accounts))
	links := make([]storage.RelayAccountSnapshotLink, 0)
	for _, account := range accounts {
		cost, observed := upstreamProbeCost(account.Extra)
		item := storage.RelayAccount{RelayStationID: target.station.ID, ExternalID: account.ID, Name: account.Name, BaseURL: account.Credentials.BaseURL, Platform: account.Platform, Type: account.Type, Status: account.Status, Schedulable: account.Schedulable, Concurrency: account.Concurrency, CurrentConcurrency: account.CurrentConcurrency, Priority: account.Priority, PoolMode: account.Credentials.PoolMode, PoolModeRetryCount: accountPoolModeRetryCount(account), AccountPlan: remoteAccountPlan(account), CreatedAt: account.CreatedAt, LastUsedAt: account.LastUsedAt, RateMultiplier: cost, RateObservedAt: observed, SyncedAt: now}
		if cost != nil {
			item.RateSource = "upstream_probe"
		}
		local = append(local, item)
		for _, groupID := range account.GroupIDs {
			links = append(links, storage.RelayAccountSnapshotLink{AccountExternalID: account.ID, GroupExternalID: groupID})
		}
	}
	if err := s.observeStationFinancialBindings(ctx, target.station.ID); err != nil {
		return ErrAccountCopyUnavailable
	}
	s.accountFinancialMu.Lock()
	err = s.stations.RefreshAccountCopySnapshot(ctx, target.station.ID, local, links, now)
	s.accountFinancialMu.Unlock()
	if err != nil {
		return ErrAccountCopyUnavailable
	}
	if err := s.observeStationFinancialBindingsConfirmed(ctx, target.station.ID, true); err != nil {
		return ErrAccountCopyUnavailable
	}
	return nil
}
