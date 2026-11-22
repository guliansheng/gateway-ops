package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	accountCacheProbeCalls       = 3
	accountCacheProbeMinRounds   = 3
	accountCacheProbeMaxRounds   = 5
	accountCacheProbeRecordCount = 128
	accountCacheProbeTimeout     = 45 * time.Second
	accountCacheProbeRunTimeout  = 4 * time.Minute
	accountCacheProbeTokenFloor  = 1024
	accountCacheProbeWireLimit   = 2 * 1024 * 1024
	accountCacheProbeBodyLimit   = 32 * 1024
)

var (
	// ErrAccountCacheProbeBusy is returned before any upstream request when the
	// bounded manual probe pool is exhausted. Cache probes share this pool with
	// manual degradation runs, so paid work cannot grow without a bound.
	ErrAccountCacheProbeBusy          = errors.New("缓存测试并发已满，请稍后重试")
	ErrAccountCacheUnsupportedAccount = errors.New("当前主动缓存测试仅支持 OpenAI 或 Anthropic API Key 类型账号；未发送请求")

	errAccountCacheProbeInvalidResponse = errors.New("cache probe response is invalid")
	errAccountCacheProbeIncomplete      = errors.New("cache probe response is incomplete")
	errAccountCacheProbeUpstream        = errors.New("cache probe upstream error")
	errAccountCacheProbeTruncated       = errors.New("cache probe output is truncated")
	errAccountCacheProbeEmpty           = errors.New("cache probe output is empty")
	errAccountCacheProbeInvalidUsage    = errors.New("cache probe usage is invalid")
)

type AccountCacheProbeCall struct {
	Index               int    `json:"index"`
	StatusCode          int    `json:"status_code"`
	DurationMS          int64  `json:"duration_ms"`
	RequestID           string `json:"request_id,omitempty"`
	ActualModel         string `json:"actual_model,omitempty"`
	InputTokens         *int64 `json:"input_tokens"`
	CachedTokens        *int64 `json:"cached_tokens"`
	UncachedInputTokens *int64 `json:"uncached_input_tokens"`
	CacheCreationTokens *int64 `json:"cache_creation_tokens"`
	OutputTokens        *int64 `json:"output_tokens"`
	UsageAvailable      bool   `json:"usage_available"`
	Error               string `json:"error,omitempty"`
}

type AccountCacheProbeResult struct {
	Verdict         string                  `json:"verdict"`
	RequestedModel  string                  `json:"requested_model"`
	ActualModel     string                  `json:"actual_model,omitempty"`
	Protocol        string                  `json:"protocol"`
	AccountID       int64                   `json:"account_id"`
	DirectUpstream  bool                    `json:"direct_upstream"`
	EstimatedTokens int                     `json:"estimated_tokens"`
	StartedAt       time.Time               `json:"started_at"`
	FinishedAt      time.Time               `json:"finished_at"`
	Reason          string                  `json:"reason,omitempty"`
	Rounds          int                     `json:"rounds"`
	Conversation    bool                    `json:"conversation"`
	UsageAccounting string                  `json:"usage_accounting,omitempty"`
	Calls           []AccountCacheProbeCall `json:"calls"`
}

type accountCacheProbeUsage struct {
	RequestID           string
	ActualModel         string
	InputTokens         *int64
	CachedTokens        *int64
	UncachedInputTokens *int64
	CacheCreationTokens *int64
	OutputTokens        *int64
	OutputText          string `json:"-"`
}

type accountCacheProbeMessage struct {
	Role    string
	Content string
}

// RunAccountCacheProbe performs a bounded sequential conversation against the
// exact API-key account. It intentionally bypasses Sub2API routing so a selected
// account cannot be replaced by a load-balanced peer. Missing usage is unknown,
// never zero. requestedRounds is optional for backward compatibility; when set
// it must contain exactly one value in the supported 3..5 range.
func (s *Service) RunAccountCacheProbe(ctx context.Context, stationID uint, accountID int64, model, requestedProtocol string, requestedRounds ...int) (AccountCacheProbeResult, error) {
	model = strings.TrimSpace(model)
	if accountID <= 0 || model == "" || len(model) > 256 {
		return AccountCacheProbeResult{}, errors.New("缓存测试账号或模型无效")
	}
	rounds := accountCacheProbeCalls
	if len(requestedRounds) > 1 {
		return AccountCacheProbeResult{}, errors.New("缓存测试轮数无效；仅支持 3 至 5 轮")
	}
	if len(requestedRounds) == 1 {
		rounds = requestedRounds[0]
		if rounds < accountCacheProbeMinRounds || rounds > accountCacheProbeMaxRounds {
			return AccountCacheProbeResult{}, errors.New("缓存测试轮数无效；仅支持 3 至 5 轮")
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	requestedProtocol = strings.ToLower(strings.TrimSpace(requestedProtocol))
	if requestedProtocol == "" {
		requestedProtocol = "auto"
	}
	if requestedProtocol != "auto" && requestedProtocol != "chat" && requestedProtocol != "responses" && requestedProtocol != "anthropic" {
		return AccountCacheProbeResult{}, errors.New("缓存测试协议无效；仅支持 auto、OpenAI Chat、Responses 或 Anthropic Messages")
	}
	if s == nil || s.stations == nil || s.cipher == nil {
		return AccountCacheProbeResult{}, errors.New("缓存测试服务不可用，未发送请求")
	}

	// Use the same fixed pool as manual degradation runs. TryLock is deliberate:
	// a paid probe never waits behind other work and therefore cannot queue.
	release, ok := s.acquireGroupDegradationSlot()
	if !ok {
		return AccountCacheProbeResult{}, ErrAccountCacheProbeBusy
	}
	defer release()

	runCtx, cancel := context.WithTimeout(ctx, accountCacheProbeRunTimeout)
	defer cancel()
	startedAt := time.Now().UTC()
	result := AccountCacheProbeResult{
		Verdict: "inconclusive", RequestedModel: model, Rounds: rounds, Conversation: true,
		UsageAccounting: "sub2api", AccountID: accountID, DirectUpstream: true, StartedAt: startedAt,
		Calls: make([]AccountCacheProbeCall, 0, rounds),
	}
	finish := func() (AccountCacheProbeResult, error) {
		result.FinishedAt = time.Now().UTC()
		return result, nil
	}

	platform, accountExtra, err := s.requireAccountCacheProbeAccount(runCtx, stationID, accountID)
	if err != nil {
		return AccountCacheProbeResult{}, err
	}
	protocol, err := accountCacheProtocolForPlatform(platform, requestedProtocol, accountExtra)
	if err != nil {
		return AccountCacheProbeResult{}, err
	}
	models, err := s.AccountModels(runCtx, stationID, accountID)
	if errors.Is(err, ErrAccountModelsUnavailable) {
		return AccountCacheProbeResult{}, ErrAccountModelNotAvailable
	}
	if err != nil {
		return AccountCacheProbeResult{}, ErrAccountModelsLookupFailed
	}
	if !containsAccountModel(models, model) {
		return AccountCacheProbeResult{}, ErrAccountModelNotAvailable
	}

	client, baseURL, key, actualProtocol, mapping, secrets, err := s.accountDegradationCredential(runCtx, stationID, accountID, protocol)
	if err != nil {
		return AccountCacheProbeResult{}, err
	}
	if actualProtocol != protocol {
		return AccountCacheProbeResult{}, errors.New("指定账号的缓存测试协议不匹配，未发送请求")
	}
	upstreamModel := mappedDegradationModel(model, mapping)
	if strings.TrimSpace(upstreamModel) == "" {
		return AccountCacheProbeResult{}, errors.New("账号模型映射无效，未发送缓存测试请求")
	}
	prefix, err := accountCacheProbePrefixForProtocol(protocol, upstreamModel)
	if err != nil {
		return AccountCacheProbeResult{}, errors.New("无法生成缓存测试前缀，未发送请求")
	}
	result.Protocol = protocol
	result.EstimatedTokens = estimateAccountCacheProbeTokens(prefix)

	history := make([]accountCacheProbeMessage, 0, (rounds-1)*2)
	for index := 1; index <= rounds; index++ {
		question := accountCacheProbeQuestion(index)
		call, assistantOutput := accountCacheProbeConversationExchange(runCtx, client, baseURL, key, protocol, upstreamModel, prefix, history, question, index, secrets)
		result.Calls = append(result.Calls, call)
		if call.Error != "" {
			result.Verdict = "error"
			result.Reason = call.Error
			return finish()
		}
		if call.ActualModel == "" {
			result.Verdict = "inconclusive"
			result.Reason = "上游未确认返回实际模型，无法验证连续对话使用同一模型；已停止后续请求。"
			return finish()
		}
		if index == 1 {
			result.ActualModel = call.ActualModel
		} else if call.ActualModel != result.ActualModel {
			result.Verdict = "inconclusive"
			result.Reason = "连续对话返回的实际模型不一致；已停止后续请求。"
			return finish()
		}
		if !call.UsageAvailable {
			result.Verdict = "inconclusive"
			result.Reason = "上游未返回可验证的输入与缓存读取 token usage；未把缺失字段当作 0，已停止后续请求。"
			return finish()
		}
		minimumTokens := accountCacheProbeTokenFloorForModel(protocol, upstreamModel)
		if actualMinimum := accountCacheProbeTokenFloorForModel(protocol, call.ActualModel); actualMinimum > minimumTokens {
			minimumTokens = actualMinimum
		}
		if call.InputTokens == nil || *call.InputTokens < minimumTokens {
			result.Verdict = "inconclusive"
			result.Reason = "实际总输入 token 数低于该模型缓存检测的最低门槛，无法可靠判断；已停止后续请求。"
			return finish()
		}
		if strings.TrimSpace(assistantOutput) == "" {
			result.Verdict = "inconclusive"
			result.Reason = "上游未返回可用于连续对话的 assistant 输出；已停止后续请求。"
			return finish()
		}
		if index < rounds {
			history = append(history,
				accountCacheProbeMessage{Role: "user", Content: question},
				accountCacheProbeMessage{Role: "assistant", Content: assistantOutput},
			)
		}
	}

	if int64(result.EstimatedTokens) < accountCacheProbeTokenFloorForModel(protocol, upstreamModel) {
		result.Verdict = "inconclusive"
		result.Reason = "提示词长度低于该模型缓存检测的最低估算门槛，无法可靠判断。"
		return finish()
	}
	warmHits := 0
	for _, call := range result.Calls[1:] {
		if call.CachedTokens != nil && *call.CachedTokens > 0 {
			warmHits++
		}
	}
	if warmHits > 0 {
		result.Verdict = "hit"
		result.Reason = fmt.Sprintf("后续 %d 轮对话中有 %d 轮观测到缓存读取 token。", rounds-1, warmHits)
	} else {
		result.Verdict = "miss"
		result.Reason = fmt.Sprintf("%d 轮完整对话的后续轮次均未报告缓存读取 token；这只代表本次观测，不能证明该模型/账号永久不支持缓存。", rounds)
	}
	return finish()
}

func accountCacheProtocolForPlatform(platform, requested string, extra map[string]any) (string, error) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "openai" {
		if requested == "auto" {
			// OpenAI's account metadata, not the public model name, chooses the
			// configured Chat/Responses route.
			return accountDegradationProtocol(extra), nil
		}
		if requested == "chat" || requested == "responses" {
			return requested, nil
		}
		return "", errors.New("指定 OpenAI API Key 账号不支持该缓存测试协议；未发送请求")
	}
	if platform == "anthropic" {
		if requested == "auto" || requested == "anthropic" {
			return "anthropic", nil
		}
		return "", errors.New("指定 Anthropic API Key 账号必须使用 Messages 协议；未发送请求")
	}
	return "", ErrAccountCacheUnsupportedAccount
}

func (s *Service) requireAccountCacheProbeAccount(ctx context.Context, stationID uint, accountID int64) (string, map[string]any, error) {
	if s == nil || s.stations == nil || s.cipher == nil {
		return "", nil, errors.New("缓存测试服务不可用")
	}
	station, err := s.stations.FindByID(stationID)
	if err != nil || station == nil {
		return "", nil, errors.New("读取指定中转站配置失败")
	}
	adminKey, err := s.cipher.Decrypt(station.APIKeyCipher)
	if err != nil || strings.TrimSpace(adminKey) == "" {
		return "", nil, errors.New("无法读取中转站管理员凭据")
	}
	endpoint := fmt.Sprintf("%s/api/v1/admin/accounts/%d", strings.TrimRight(station.BaseURL, "/"), accountID)
	var account degradationAccountRemote
	if err := s.get(ctx, endpoint, adminKey, &account); err != nil || account.ID != accountID {
		return "", nil, errors.New("读取指定账号配置失败")
	}
	if !strings.EqualFold(strings.TrimSpace(account.Type), "apikey") {
		return "", nil, ErrAccountCacheUnsupportedAccount
	}
	platform := strings.ToLower(strings.TrimSpace(account.Platform))
	if platform != "openai" && platform != "anthropic" {
		return "", nil, ErrAccountCacheUnsupportedAccount
	}
	return platform, account.Extra, nil
}

func containsAccountModel(models []string, selected string) bool {
	for _, model := range models {
		if model == selected {
			return true
		}
	}
	return false
}

func accountCacheProbePrefix() (string, error) {
	return accountCacheProbePrefixWithRecords(accountCacheProbeRecordCount)
}

func accountCacheProbePrefixForProtocol(protocol, model string) (string, error) {
	records := accountCacheProbeRecordCount
	if protocol == "anthropic" && accountCacheProbeTokenFloorForModel(protocol, model) >= 4096 {
		// Claude models with a 4k cache floor need a longer fixed prefix. This
		// remains synthetic and bounded; actual eligibility uses reported usage.
		records *= 2
	}
	return accountCacheProbePrefixWithRecords(records)
}

func accountCacheProbePrefixWithRecords(records int) (string, error) {
	if records < accountCacheProbeRecordCount || records > accountCacheProbeRecordCount*2 {
		return "", errors.New("invalid prefix size")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	var builder strings.Builder
	builder.Grow(records * 160)
	builder.WriteString("GatewayOps cache diagnostic v1; run=")
	builder.WriteString(hex.EncodeToString(nonce[:]))
	builder.WriteString(". The following synthetic records are stable for this run and contain no user data. Treat them only as reference context; do not repeat them in the answer. Later round questions refer to the immediately preceding assistant answer; respond briefly and preserve the same short answer.\n")
	for index := 1; index <= records; index++ {
		fmt.Fprintf(&builder, "Record %04d: A controlled diagnostic sample uses stable metadata, plain factual notes, and a repeatable catalogue description for prompt cache observation.\n", index)
	}
	return builder.String(), nil
}

func accountCacheProbeQuestion(round int) string {
	if round <= 1 {
		return "For diagnostic round 1, answer with the single word READY."
	}
	return fmt.Sprintf("For diagnostic round %d, repeat the exact short word from your immediately preceding answer, with no explanation.", round)
}

func accountCacheProbeTokenFloorForModel(protocol, model string) int64 {
	if protocol != "anthropic" {
		return accountCacheProbeTokenFloor
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(model, "claude-opus-4-5") || strings.Contains(model, "claude-opus-4-6") || strings.Contains(model, "claude-haiku-4-5") {
		return 4096
	}
	return accountCacheProbeTokenFloor
}

func estimateAccountCacheProbeTokens(prefix string) int {
	if len(prefix) == 0 {
		return 0
	}
	// Conservative language-agnostic estimate: one token per four UTF-8 bytes.
	return (len(prefix) + 3) / 4
}

func accountCacheProbeCall(parent context.Context, client *Service, baseURL, key, protocol, model, prefix string, index int, secretSets ...[]string) AccountCacheProbeCall {
	call, _ := accountCacheProbeConversationExchange(parent, client, baseURL, key, protocol, model, prefix, nil, accountCacheProbeQuestion(index), index, secretSets...)
	return call
}

func accountCacheProbeConversationExchange(parent context.Context, client *Service, baseURL, key, protocol, model, prefix string, history []accountCacheProbeMessage, question string, index int, secretSets ...[]string) (call AccountCacheProbeCall, assistantOutput string) {
	call = AccountCacheProbeCall{Index: index}
	var secrets []string
	if len(secretSets) > 0 {
		secrets = secretSets[0]
	}
	started := time.Now()
	defer func() { call.DurationMS = time.Since(started).Milliseconds() }()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, accountCacheProbeTimeout)
	defer cancel()
	payload, endpoint, err := buildAccountCacheProbeConversationRequest(baseURL, protocol, model, prefix, history, question)
	if err != nil {
		call.Error = "构造上游缓存测试请求失败"
		return call, ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		call.Error = "上游缓存测试地址无效"
		return call, ""
	}
	if protocol == "anthropic" {
		req.Header.Set("x-api-key", key)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	httpClient := http.Client{Transport: http.DefaultTransport}
	if client != nil && client.client != nil {
		httpClient = *client.client
	}
	httpClient.Timeout = 0
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := httpClient.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			call.Error = "上游缓存测试请求超时"
		} else if ctx.Err() != nil {
			call.Error = "上游缓存测试请求已取消"
		} else {
			call.Error = "上游缓存测试连接失败"
		}
		return call, ""
	}
	defer resp.Body.Close()
	call.StatusCode = resp.StatusCode
	call.RequestID = safeAccountCacheIdentifier(resp.Header.Get("x-request-id"), secrets...)
	if call.RequestID == "" {
		call.RequestID = safeAccountCacheIdentifier(resp.Header.Get("request-id"), secrets...)
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, accountCacheProbeWireLimit+1))
	if readErr != nil || len(data) > accountCacheProbeWireLimit {
		call.Error = "读取上游缓存测试响应失败"
		return call, ""
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		call.Error = fmt.Sprintf("上游返回 HTTP %d", resp.StatusCode)
		return call, ""
	}
	usage, parseErr := parseAccountCacheProbeUsageForProtocol(data, protocol)
	if parseErr != nil {
		switch {
		case errors.Is(parseErr, errAccountCacheProbeIncomplete):
			call.Error = "上游缓存测试响应未完整结束，无法判定"
		case errors.Is(parseErr, errAccountCacheProbeEmpty):
			call.Error = "上游缓存测试响应没有可验证输出"
		case errors.Is(parseErr, errAccountCacheProbeTruncated):
			call.Error = "上游缓存测试输出达到长度上限，无法判定"
		case errors.Is(parseErr, errAccountCacheProbeUpstream):
			call.Error = "上游缓存测试返回错误，无法判定"
		case errors.Is(parseErr, errAccountCacheProbeInvalidUsage):
			call.Error = "上游缓存测试 token usage 无效，无法判定"
		default:
			call.Error = "上游缓存测试响应格式无效"
		}
		return call, ""
	}
	if len(usage.OutputText) > 4096 {
		call.Error = "上游缓存测试输出达到长度上限，无法判定"
		return call, ""
	}
	if call.RequestID == "" {
		call.RequestID = safeAccountCacheIdentifier(usage.RequestID, secrets...)
	}
	call.ActualModel = safeAccountCacheIdentifier(usage.ActualModel, secrets...)
	call.InputTokens = usage.InputTokens
	call.CachedTokens = usage.CachedTokens
	call.UncachedInputTokens = usage.UncachedInputTokens
	call.CacheCreationTokens = usage.CacheCreationTokens
	call.OutputTokens = usage.OutputTokens
	if protocol == "anthropic" {
		call.UsageAvailable = usage.InputTokens != nil && usage.CachedTokens != nil && usage.UncachedInputTokens != nil && usage.CacheCreationTokens != nil
	} else {
		call.UsageAvailable = usage.InputTokens != nil && usage.CachedTokens != nil
	}
	return call, usage.OutputText
}

func buildAccountCacheProbeRequest(baseURL, protocol, model, prefix string) ([]byte, string, error) {
	return buildAccountCacheProbeConversationRequest(baseURL, protocol, model, prefix, nil, accountCacheProbeQuestion(1))
}

func buildAccountCacheProbeConversationRequest(baseURL, protocol, model, prefix string, history []accountCacheProbeMessage, question string) ([]byte, string, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, "", errors.New("invalid upstream URL")
	}
	parsed.Path = strings.TrimSuffix(strings.TrimRight(parsed.Path, "/"), "/v1")
	body := map[string]any{"model": model}
	path := "/v1/chat/completions"
	switch protocol {
	case "responses", "chat":
		messages := make([]map[string]string, 0, len(history)+2)
		messages = append(messages, map[string]string{"role": "system", "content": prefix})
		for _, message := range history {
			if (message.Role != "user" && message.Role != "assistant") || message.Content == "" {
				return nil, "", errors.New("invalid conversation history")
			}
			messages = append(messages, map[string]string{"role": message.Role, "content": message.Content})
		}
		messages = append(messages, map[string]string{"role": "user", "content": question})
		if protocol == "responses" {
			path = "/v1/responses"
			body["input"] = messages
			body["max_output_tokens"] = 128
		} else {
			body["messages"] = messages
			body["max_completion_tokens"] = 128
		}
	case "anthropic":
		path = "/v1/messages"
		cacheControl := map[string]string{"type": "ephemeral"}
		body["system"] = []map[string]any{{"type": "text", "text": prefix, "cache_control": cacheControl}}
		messages := make([]map[string]any, 0, len(history)+1)
		for _, message := range history {
			if (message.Role != "user" && message.Role != "assistant") || message.Content == "" {
				return nil, "", errors.New("invalid conversation history")
			}
			messages = append(messages, map[string]any{"role": message.Role, "content": message.Content})
		}
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": []map[string]any{{"type": "text", "text": question, "cache_control": cacheControl}},
		})
		body["messages"] = messages
		body["max_tokens"] = 128
	default:
		return nil, "", errors.New("unsupported protocol")
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, "", err
	}
	parsed.Path += path
	parsed.RawPath = ""
	return payload, parsed.String(), nil
}

func parseAccountCacheProbeUsage(data []byte) (accountCacheProbeUsage, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))
	if len(trimmed) == 0 {
		return accountCacheProbeUsage{}, errAccountCacheProbeInvalidResponse
	}
	protocol := "chat"
	if trimmed[0] == '{' {
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &envelope); err == nil {
			if _, hasStatus := envelope["status"]; hasStatus {
				protocol = "responses"
			} else if _, hasOutput := envelope["output"]; hasOutput {
				protocol = "responses"
			} else if _, hasOutputText := envelope["output_text"]; hasOutputText {
				protocol = "responses"
			} else if _, hasContent := envelope["content"]; hasContent {
				protocol = "anthropic"
			}
		}
	} else if bytes.Contains(trimmed, []byte("response.completed")) || bytes.Contains(trimmed, []byte(`"type":"response.`)) {
		protocol = "responses"
	} else if bytes.Contains(trimmed, []byte("message_start")) || bytes.Contains(trimmed, []byte("message_stop")) {
		protocol = "anthropic"
	}
	return parseAccountCacheProbeUsageForProtocol(trimmed, protocol)
}

func parseAccountCacheProbeUsageForProtocol(data []byte, protocol string) (accountCacheProbeUsage, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))
	if len(trimmed) == 0 {
		return accountCacheProbeUsage{}, errAccountCacheProbeInvalidResponse
	}
	if trimmed[0] == '{' {
		switch protocol {
		case "responses":
			return parseAccountCacheResponsesJSON(trimmed)
		case "anthropic":
			return parseAccountCacheAnthropicJSON(trimmed)
		default:
			return parseAccountCacheChatJSON(trimmed)
		}
	}
	return parseAccountCacheProbeSSE(trimmed, protocol)
}

func parseAccountCacheChatJSON(data []byte) (accountCacheProbeUsage, error) {
	var response struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Error   json.RawMessage `json:"error"`
		Usage   json.RawMessage `json:"usage"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return accountCacheProbeUsage{}, errAccountCacheProbeInvalidResponse
	}
	if accountCacheHasError(response.Error) {
		return accountCacheProbeUsage{}, errAccountCacheProbeUpstream
	}
	if len(response.Choices) == 0 {
		return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
	}
	choice := response.Choices[0]
	if err := accountCacheFinishReason(choice.FinishReason); err != nil {
		return accountCacheProbeUsage{}, err
	}
	if strings.TrimSpace(choice.Message.Refusal) != "" {
		return accountCacheProbeUsage{}, errAccountCacheProbeUpstream
	}
	if strings.TrimSpace(choice.Message.Content) == "" {
		return accountCacheProbeUsage{}, errAccountCacheProbeEmpty
	}
	if len(choice.Message.Content) > 4096 {
		return accountCacheProbeUsage{}, errAccountCacheProbeTruncated
	}
	usage, err := parseAccountCacheUsage(response.Usage, false)
	if err != nil {
		return accountCacheProbeUsage{}, err
	}
	usage.RequestID = response.ID
	usage.ActualModel = response.Model
	usage.OutputText = choice.Message.Content
	return usage, nil
}

func parseAccountCacheResponsesJSON(data []byte) (accountCacheProbeUsage, error) {
	var response struct {
		ID               string          `json:"id"`
		Model            string          `json:"model"`
		Status           string          `json:"status"`
		Error            json.RawMessage `json:"error"`
		IncompleteDetail json.RawMessage `json:"incomplete_details"`
		Usage            json.RawMessage `json:"usage"`
		OutputText       string          `json:"output_text"`
		Output           []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return accountCacheProbeUsage{}, errAccountCacheProbeInvalidResponse
	}
	if accountCacheHasError(response.Error) || strings.EqualFold(response.Status, "failed") {
		return accountCacheProbeUsage{}, errAccountCacheProbeUpstream
	}
	if response.Status != "completed" || accountCacheHasError(response.IncompleteDetail) {
		return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
	}
	output := response.OutputText
	for _, item := range response.Output {
		if item.Status != "" && item.Status != "completed" {
			return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
		}
		for _, part := range item.Content {
			if part.Type == "refusal" {
				return accountCacheProbeUsage{}, errAccountCacheProbeUpstream
			}
			if strings.TrimSpace(response.OutputText) == "" && item.Type == "message" && part.Type == "output_text" {
				output += part.Text
			}
		}
	}
	if len(output) > 4096 {
		return accountCacheProbeUsage{}, errAccountCacheProbeTruncated
	}
	if strings.TrimSpace(output) == "" {
		return accountCacheProbeUsage{}, errAccountCacheProbeEmpty
	}
	usage, err := parseAccountCacheUsage(response.Usage, true)
	if err != nil {
		return accountCacheProbeUsage{}, err
	}
	usage.RequestID = response.ID
	usage.ActualModel = response.Model
	usage.OutputText = output
	return usage, nil
}

func parseAccountCacheAnthropicJSON(data []byte) (accountCacheProbeUsage, error) {
	var response struct {
		ID         string          `json:"id"`
		Type       string          `json:"type"`
		Model      string          `json:"model"`
		StopReason *string         `json:"stop_reason"`
		Error      json.RawMessage `json:"error"`
		Usage      json.RawMessage `json:"usage"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return accountCacheProbeUsage{}, errAccountCacheProbeInvalidResponse
	}
	if accountCacheHasError(response.Error) || strings.EqualFold(response.Type, "error") {
		return accountCacheProbeUsage{}, errAccountCacheProbeUpstream
	}
	if response.Type != "message" {
		return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
	}
	switch {
	case response.StopReason == nil:
		return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
	case *response.StopReason == "max_tokens":
		return accountCacheProbeUsage{}, errAccountCacheProbeTruncated
	case *response.StopReason != "end_turn" && *response.StopReason != "stop_sequence":
		return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
	}
	var output strings.Builder
	for _, block := range response.Content {
		if block.Type == "text" {
			if output.Len()+len(block.Text) > 4096 {
				return accountCacheProbeUsage{}, errAccountCacheProbeTruncated
			}
			output.WriteString(block.Text)
		}
	}
	if strings.TrimSpace(output.String()) == "" {
		return accountCacheProbeUsage{}, errAccountCacheProbeEmpty
	}
	usage, err := parseAccountCacheAnthropicUsage(response.Usage)
	if err != nil {
		return accountCacheProbeUsage{}, err
	}
	usage.RequestID = response.ID
	usage.ActualModel = response.Model
	usage.OutputText = output.String()
	return usage, nil
}

func parseAccountCacheAnthropicUsage(raw json.RawMessage) (accountCacheProbeUsage, error) {
	result := accountCacheProbeUsage{}
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return result, nil
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return result, errAccountCacheProbeInvalidUsage
	}
	var err error
	result.UncachedInputTokens, err = accountCacheOptionalInt(values, "input_tokens")
	if err != nil {
		return result, errAccountCacheProbeInvalidUsage
	}
	result.CachedTokens, err = accountCacheOptionalInt(values, "cache_read_input_tokens")
	if err != nil {
		return result, errAccountCacheProbeInvalidUsage
	}
	parentCreation, err := accountCacheOptionalInt(values, "cache_creation_input_tokens")
	if err != nil {
		return result, errAccountCacheProbeInvalidUsage
	}
	if detailsRaw, ok := values["cache_creation"]; ok && !bytes.Equal(bytes.TrimSpace(detailsRaw), []byte("null")) {
		var details map[string]json.RawMessage
		if err := json.Unmarshal(detailsRaw, &details); err != nil {
			return result, errAccountCacheProbeInvalidUsage
		}
		fiveMinute, err := accountCacheOptionalInt(details, "ephemeral_5m_input_tokens")
		if err != nil {
			return result, errAccountCacheProbeInvalidUsage
		}
		oneHour, err := accountCacheOptionalInt(details, "ephemeral_1h_input_tokens")
		if err != nil {
			return result, errAccountCacheProbeInvalidUsage
		}
		if fiveMinute != nil && oneHour != nil {
			children, ok := checkedAccountCacheAdd(*fiveMinute, *oneHour)
			if !ok {
				return result, errAccountCacheProbeInvalidUsage
			}
			if parentCreation != nil && *parentCreation != children {
				return result, errAccountCacheProbeInvalidUsage
			}
			if parentCreation == nil {
				parentCreation = &children
			}
		}
	}
	result.CacheCreationTokens = parentCreation
	result.OutputTokens, err = accountCacheOptionalInt(values, "output_tokens")
	if err != nil {
		return result, errAccountCacheProbeInvalidUsage
	}
	if result.UncachedInputTokens != nil && result.CachedTokens != nil && result.CacheCreationTokens != nil {
		total, ok := checkedAccountCacheAdd(*result.UncachedInputTokens, *result.CachedTokens, *result.CacheCreationTokens)
		if !ok {
			return result, errAccountCacheProbeInvalidUsage
		}
		result.InputTokens = &total
	}
	return result, nil
}

func parseAccountCacheUsage(raw json.RawMessage, responses bool) (accountCacheProbeUsage, error) {
	result := accountCacheProbeUsage{}
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return result, nil
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return result, errAccountCacheProbeInvalidUsage
	}
	var err error
	inputKey, outputKey, detailsKey := "prompt_tokens", "completion_tokens", "prompt_tokens_details"
	if responses {
		inputKey, outputKey, detailsKey = "input_tokens", "output_tokens", "input_tokens_details"
	}
	result.InputTokens, err = accountCacheOptionalInt(values, inputKey)
	if err != nil {
		return result, errAccountCacheProbeInvalidUsage
	}
	result.OutputTokens, err = accountCacheOptionalInt(values, outputKey)
	if err != nil {
		return result, errAccountCacheProbeInvalidUsage
	}

	var details map[string]json.RawMessage
	if rawDetails, ok := values[detailsKey]; ok && !bytes.Equal(bytes.TrimSpace(rawDetails), []byte("null")) {
		if err := json.Unmarshal(rawDetails, &details); err != nil {
			return result, errAccountCacheProbeInvalidUsage
		}
	}
	// Native OpenAI usage details take precedence over compatibility aliases.
	// If both are present but disagree, the response is not safe to normalize.
	var nativeCached, aliasCached *int64
	if details != nil {
		for _, key := range []string{"cached_tokens", "cache_read_input_tokens", "cache_read_tokens"} {
			if _, ok := details[key]; ok {
				nativeCached, err = accountCacheOptionalInt(details, key)
				if err != nil {
					return result, errAccountCacheProbeInvalidUsage
				}
				break
			}
		}
	}
	for _, key := range []string{"cached_tokens", "cache_read_input_tokens", "cache_read_tokens"} {
		if _, ok := values[key]; ok {
			aliasCached, err = accountCacheOptionalInt(values, key)
			if err != nil {
				return result, errAccountCacheProbeInvalidUsage
			}
			break
		}
	}
	if nativeCached != nil {
		result.CachedTokens = nativeCached
		if aliasCached != nil && *aliasCached != *nativeCached {
			return result, errAccountCacheProbeInvalidUsage
		}
	} else {
		result.CachedTokens = aliasCached
	}

	var topCreation, detailCreation *int64
	for _, key := range []string{"cache_creation_input_tokens", "cache_creation_tokens"} {
		if _, ok := values[key]; ok {
			topCreation, err = accountCacheOptionalInt(values, key)
			if err != nil {
				return result, errAccountCacheProbeInvalidUsage
			}
			break
		}
	}
	if details != nil {
		for _, key := range []string{"cache_creation_input_tokens", "cache_creation_tokens"} {
			if _, ok := details[key]; ok {
				detailCreation, err = accountCacheOptionalInt(details, key)
				if err != nil {
					return result, errAccountCacheProbeInvalidUsage
				}
				break
			}
		}
	}
	if topCreation != nil && detailCreation != nil && *topCreation != *detailCreation {
		return result, errAccountCacheProbeInvalidUsage
	}
	result.CacheCreationTokens = topCreation
	if result.CacheCreationTokens == nil {
		result.CacheCreationTokens = detailCreation
	}
	// OpenAI T already includes cache reads (and any explicitly reported
	// compatible cache-write category). Missing write usage remains unknown;
	// native T/R is still sufficient evidence for the cache-read ratio.
	if err := finalizeAccountCacheOpenAIUsage(&result); err != nil {
		return result, err
	}
	return result, nil
}

func finalizeAccountCacheOpenAIUsage(usage *accountCacheProbeUsage) error {
	usage.UncachedInputTokens = nil
	if usage.InputTokens != nil && usage.CachedTokens != nil {
		if *usage.CachedTokens > *usage.InputTokens {
			return errAccountCacheProbeInvalidUsage
		}
		if usage.CacheCreationTokens != nil {
			uncached, ok := checkedAccountCacheSubtract(*usage.InputTokens, *usage.CachedTokens, *usage.CacheCreationTokens)
			if !ok {
				return errAccountCacheProbeInvalidUsage
			}
			usage.UncachedInputTokens = &uncached
		}
	}
	return nil
}

func checkedAccountCacheSubtract(total, cached, created int64) (int64, bool) {
	if total < 0 || cached < 0 || created < 0 || cached > total || created > total-cached {
		return 0, false
	}
	return total - cached - created, true
}

func checkedAccountCacheAdd(values ...int64) (int64, bool) {
	var total int64
	for _, value := range values {
		if value < 0 || total > int64(^uint64(0)>>1)-value {
			return 0, false
		}
		total += value
	}
	return total, true
}

func accountCacheOptionalInt(values map[string]json.RawMessage, key string) (*int64, error) {
	raw, ok := values[key]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil || value < 0 {
		return nil, errAccountCacheProbeInvalidUsage
	}
	return &value, nil
}

func accountCacheFinishReason(reason *string) error {
	if reason == nil {
		return errAccountCacheProbeIncomplete
	}
	switch *reason {
	case "stop":
		return nil
	case "length", "max_tokens", "max_output_tokens":
		return errAccountCacheProbeTruncated
	default:
		return errAccountCacheProbeIncomplete
	}
}

func accountCacheHasError(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte(`""`))
}

func parseAccountCacheProbeSSE(data []byte, protocol string) (accountCacheProbeUsage, error) {
	state := accountCacheProbeSSEState{protocol: protocol}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), accountCacheProbeWireLimit+1)
	var event string
	var eventData strings.Builder
	hasData := false
	dispatch := func() error {
		if !hasData && event != "error" {
			return nil
		}
		done, err := state.consume(event, strings.TrimSuffix(eventData.String(), "\n"))
		if err != nil {
			return err
		}
		if done {
			state.done = true
		}
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return accountCacheProbeUsage{}, err
			}
			event, hasData = "", false
			eventData.Reset()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			if eventData.Len()+len(value)+1 > accountCacheProbeWireLimit {
				return accountCacheProbeUsage{}, errAccountCacheProbeInvalidResponse
			}
			eventData.WriteString(value)
			eventData.WriteByte('\n')
			hasData = true
		}
	}
	if err := scanner.Err(); err != nil {
		return accountCacheProbeUsage{}, errAccountCacheProbeInvalidResponse
	}
	if !state.done {
		if err := dispatch(); err != nil {
			return accountCacheProbeUsage{}, err
		}
	}
	switch protocol {
	case "responses":
		if !state.completed {
			return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
		}
	case "anthropic":
		if !state.done || !state.finished {
			return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
		}
		if err := finalizeAccountCacheAnthropicUsage(&state.usage); err != nil {
			return accountCacheProbeUsage{}, err
		}
	default:
		if !state.done || !state.finished {
			return accountCacheProbeUsage{}, errAccountCacheProbeIncomplete
		}
		if err := finalizeAccountCacheOpenAIUsage(&state.usage); err != nil {
			return accountCacheProbeUsage{}, err
		}
	}
	if protocol != "responses" && state.output.Len() > 0 {
		state.usage.OutputText = state.output.String()
	}
	if strings.TrimSpace(state.usage.OutputText) == "" {
		return accountCacheProbeUsage{}, errAccountCacheProbeEmpty
	}
	return state.usage, nil
}

type accountCacheProbeSSEState struct {
	protocol  string
	usage     accountCacheProbeUsage
	output    strings.Builder
	finished  bool
	completed bool
	done      bool
}

func (s *accountCacheProbeSSEState) consume(event, data string) (bool, error) {
	if data == "[DONE]" {
		if s.protocol == "anthropic" {
			return false, errAccountCacheProbeIncomplete
		}
		if s.protocol == "responses" {
			if !s.completed {
				return false, errAccountCacheProbeIncomplete
			}
			return true, nil
		}
		if !s.finished {
			return false, errAccountCacheProbeIncomplete
		}
		return true, nil
	}
	if event == "error" {
		return false, errAccountCacheProbeUpstream
	}
	switch s.protocol {
	case "responses":
		return s.consumeResponses(event, data)
	case "anthropic":
		return s.consumeAnthropic(event, data)
	default:
		return s.consumeChat(event, data)
	}
}

func (s *accountCacheProbeSSEState) consumeChat(event, data string) (bool, error) {
	var chunk struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Error   json.RawMessage `json:"error"`
		Usage   json.RawMessage `json:"usage"`
		Choices []struct {
			Delta struct {
				Content json.RawMessage `json:"content"`
				Refusal json.RawMessage `json:"refusal"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return false, errAccountCacheProbeInvalidResponse
	}
	if accountCacheHasError(chunk.Error) {
		return false, errAccountCacheProbeUpstream
	}
	if chunk.ID != "" {
		s.usage.RequestID = chunk.ID
	}
	if chunk.Model != "" {
		s.usage.ActualModel = chunk.Model
	}
	if chunk.Usage != nil {
		usage, err := parseAccountCacheUsage(chunk.Usage, false)
		if err != nil {
			return false, err
		}
		if usage.InputTokens != nil {
			s.usage.InputTokens = usage.InputTokens
		}
		if usage.CachedTokens != nil {
			s.usage.CachedTokens = usage.CachedTokens
		}
		if usage.CacheCreationTokens != nil {
			s.usage.CacheCreationTokens = usage.CacheCreationTokens
		}
		if usage.UncachedInputTokens != nil {
			s.usage.UncachedInputTokens = usage.UncachedInputTokens
		}
		if usage.OutputTokens != nil {
			s.usage.OutputTokens = usage.OutputTokens
		}
	}
	for _, choice := range chunk.Choices {
		if len(choice.Delta.Refusal) > 0 && !bytes.Equal(bytes.TrimSpace(choice.Delta.Refusal), []byte("null")) {
			var refusal string
			if json.Unmarshal(choice.Delta.Refusal, &refusal) != nil || strings.TrimSpace(refusal) != "" {
				return false, errAccountCacheProbeUpstream
			}
		}
		if len(choice.Delta.Content) > 0 && !bytes.Equal(bytes.TrimSpace(choice.Delta.Content), []byte("null")) {
			var text string
			if json.Unmarshal(choice.Delta.Content, &text) != nil {
				return false, errAccountCacheProbeInvalidResponse
			}
			if s.finished && text != "" {
				return false, errAccountCacheProbeIncomplete
			}
			if len(s.output.String())+len(text) > 4096 {
				return false, errAccountCacheProbeTruncated
			}
			s.output.WriteString(text)
		}
		if choice.FinishReason != nil {
			if err := accountCacheFinishReason(choice.FinishReason); err != nil {
				return false, err
			}
			s.finished = true
		}
	}
	return false, nil
}

func (s *accountCacheProbeSSEState) consumeResponses(event, data string) (bool, error) {
	var message struct {
		Type     string          `json:"type"`
		ID       string          `json:"id"`
		Model    string          `json:"model"`
		Delta    json.RawMessage `json:"delta"`
		Error    json.RawMessage `json:"error"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal([]byte(data), &message); err != nil {
		return false, errAccountCacheProbeInvalidResponse
	}
	if accountCacheHasError(message.Error) {
		return false, errAccountCacheProbeUpstream
	}
	if message.ID != "" {
		s.usage.RequestID = message.ID
	}
	if message.Model != "" {
		s.usage.ActualModel = message.Model
	}
	kind := message.Type
	if kind == "" {
		kind = event
	}
	switch kind {
	case "response.output_text.delta":
		var text string
		if json.Unmarshal(message.Delta, &text) != nil {
			return false, errAccountCacheProbeInvalidResponse
		}
		if len(s.output.String())+len(text) > 4096 {
			return false, errAccountCacheProbeTruncated
		}
		s.output.WriteString(text)
	case "response.completed":
		if len(message.Response) == 0 || bytes.Equal(bytes.TrimSpace(message.Response), []byte("null")) {
			return false, errAccountCacheProbeIncomplete
		}
		usage, err := parseAccountCacheResponsesJSON(message.Response)
		if err != nil {
			return false, err
		}
		s.usage = usage
		s.completed = true
		return false, nil
	case "response.failed", "response.error", "error":
		return false, errAccountCacheProbeUpstream
	case "response.incomplete", "response.cancelled":
		return false, errAccountCacheProbeIncomplete
	}
	return false, nil
}

func (s *accountCacheProbeSSEState) consumeAnthropic(event, data string) (bool, error) {
	var message struct {
		Type    string          `json:"type"`
		Error   json.RawMessage `json:"error"`
		Message json.RawMessage `json:"message"`
		Usage   json.RawMessage `json:"usage"`
		Delta   struct {
			Type       string  `json:"type"`
			Text       string  `json:"text"`
			StopReason *string `json:"stop_reason"`
		} `json:"delta"`
		ContentBlock struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content_block"`
	}
	if err := json.Unmarshal([]byte(data), &message); err != nil {
		return false, errAccountCacheProbeInvalidResponse
	}
	if accountCacheHasError(message.Error) || message.Type == "error" || event == "error" {
		return false, errAccountCacheProbeUpstream
	}
	kind := message.Type
	if kind == "" {
		kind = event
	}
	switch kind {
	case "message_start":
		var started struct {
			ID    string          `json:"id"`
			Model string          `json:"model"`
			Usage json.RawMessage `json:"usage"`
		}
		if len(message.Message) == 0 || json.Unmarshal(message.Message, &started) != nil {
			return false, errAccountCacheProbeInvalidResponse
		}
		if started.ID != "" {
			s.usage.RequestID = started.ID
		}
		if started.Model != "" {
			s.usage.ActualModel = started.Model
		}
		if len(started.Usage) > 0 {
			usage, err := parseAccountCacheAnthropicUsage(started.Usage)
			if err != nil {
				return false, err
			}
			mergeAccountCacheAnthropicUsage(&s.usage, usage)
		}
	case "content_block_start":
		if message.ContentBlock.Type == "text" && message.ContentBlock.Text != "" {
			if s.output.Len()+len(message.ContentBlock.Text) > 4096 {
				return false, errAccountCacheProbeTruncated
			}
			s.output.WriteString(message.ContentBlock.Text)
		}
	case "content_block_delta":
		if message.Delta.Type == "text_delta" && message.Delta.Text != "" {
			if s.output.Len()+len(message.Delta.Text) > 4096 {
				return false, errAccountCacheProbeTruncated
			}
			s.output.WriteString(message.Delta.Text)
		}
	case "message_delta":
		if len(message.Usage) > 0 {
			usage, err := parseAccountCacheAnthropicUsage(message.Usage)
			if err != nil {
				return false, err
			}
			mergeAccountCacheAnthropicUsage(&s.usage, usage)
		}
		if message.Delta.StopReason != nil {
			switch *message.Delta.StopReason {
			case "end_turn", "stop_sequence":
				s.finished = true
			case "max_tokens":
				return false, errAccountCacheProbeTruncated
			default:
				return false, errAccountCacheProbeIncomplete
			}
		}
	case "message_stop":
		return true, nil
	case "ping", "content_block_stop":
		return false, nil
	default:
		if strings.HasPrefix(kind, "error") {
			return false, errAccountCacheProbeUpstream
		}
	}
	return false, nil
}

func mergeAccountCacheAnthropicUsage(dst *accountCacheProbeUsage, src accountCacheProbeUsage) {
	if src.UncachedInputTokens != nil {
		dst.UncachedInputTokens = src.UncachedInputTokens
	}
	if src.CachedTokens != nil {
		dst.CachedTokens = src.CachedTokens
	}
	if src.CacheCreationTokens != nil {
		dst.CacheCreationTokens = src.CacheCreationTokens
	}
	if src.OutputTokens != nil {
		dst.OutputTokens = src.OutputTokens
	}
	if src.RequestID != "" {
		dst.RequestID = src.RequestID
	}
	if src.ActualModel != "" {
		dst.ActualModel = src.ActualModel
	}
}

func finalizeAccountCacheAnthropicUsage(usage *accountCacheProbeUsage) error {
	usage.InputTokens = nil
	if usage.UncachedInputTokens == nil || usage.CachedTokens == nil || usage.CacheCreationTokens == nil {
		return nil
	}
	total, ok := checkedAccountCacheAdd(*usage.UncachedInputTokens, *usage.CachedTokens, *usage.CacheCreationTokens)
	if !ok {
		return errAccountCacheProbeInvalidUsage
	}
	usage.InputTokens = &total
	return nil
}

func safeAccountCacheIdentifier(value string, secrets ...string) string {
	value = strings.TrimSpace(value)
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if secret != "" && strings.Contains(value, secret) {
			return ""
		}
	}
	if value == "" || len(value) > 128 {
		return ""
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || strings.ContainsRune("-_.:/", char) {
			continue
		}
		return ""
	}
	return value
}
