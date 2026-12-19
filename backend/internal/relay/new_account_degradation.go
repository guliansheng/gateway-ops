package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

var (
	ErrAccountModelsUnavailable  = errors.New("该账号没有可用测试模型")
	ErrAccountModelNotAvailable  = errors.New("所选模型不属于该账号的可用模型，未发送缓存测试请求")
	ErrAccountModelsLookupFailed = errors.New("读取指定账号模型失败，未发送缓存测试请求")
)

type NewAccountDegradationView struct {
	storage.AccountDegradationTask
	Result *storage.AccountDegradationResult `json:"result"`
}

func (s *Service) LatestNewAccountDegradationResult(ctx context.Context, stationID uint, accountID int64) (*NewAccountDegradationView, error) {
	task, err := s.stations.LatestNewAccountDegradationTask(ctx, stationID, accountID)
	if err != nil || task == nil {
		return nil, err
	}
	result, err := s.stations.NewAccountDegradationTaskResult(ctx, *task)
	if err != nil {
		return nil, err
	}
	return &NewAccountDegradationView{AccountDegradationTask: *task, Result: result}, nil
}

// AccountModels is a read-only admin lookup, not generation. Exact public alias
// membership is mandatory: no fallback, substring, platform-default, or judge
// substitution may turn an unavailable selection into a paid request.
func (s *Service) newAccountModelsPreflight(ctx context.Context, stationID uint, accountID int64, model, judge string) (bool, string, string) {
	models, err := s.AccountModels(ctx, stationID, accountID)
	if errors.Is(err, ErrAccountModelsUnavailable) || err == nil && len(models) == 0 {
		return false, "skipped", "账号没有可用模型；未发送请求"
	}
	if err != nil {
		return false, "failed", "读取账号模型列表失败，无法确认模型权限；未发送请求"
	}
	if model == "" || !containsAccountModel(models, model) {
		return false, "skipped", "所选测试模型不在该账号可用模型列表中；未发送请求"
	}
	if judge != "" && !containsAccountModel(models, judge) {
		return false, "skipped", "所选裁判模型不在该账号可用模型列表中；未发送请求"
	}
	return true, "", ""
}

// Resolve auto to an explicit native route. In particular, auto must never use
// Sub2API /test (which may not forward prompts) or a load-balanced group key.
func (s *Service) newAccountNativeProtocol(ctx context.Context, stationID uint, accountID int64, platform, requested string) (string, error) {
	current, extra, err := s.requireAccountCacheProbeAccount(ctx, stationID, accountID)
	if err != nil {
		return "", err
	}
	if current != platform {
		return "", ErrAccountCacheUnsupportedAccount
	}
	return accountCacheProtocolForPlatform(current, requested, extra)
}

// At most two sequential jobs, with one live claim at a time so the second
// task's stale clock never starts while the first consumes its ten-minute run.
func (s *Service) RunDueNewAccountDegradationTests(ctx context.Context) error {
	if !s.newAccountDegradationMu.TryLock() {
		return nil
	}
	defer s.newAccountDegradationMu.Unlock()
	var combined error
	for i := 0; i < 2; i++ {
		if ctx.Err() != nil {
			return errors.Join(combined, ctx.Err())
		}
		tasks, err := s.stations.ClaimNewAccountDegradationTasks(ctx, 1)
		if err != nil {
			return errors.Join(combined, err)
		}
		if len(tasks) == 0 {
			break
		}
		task := tasks[0]
		status, reason, resultID, resultJSON := s.runNewAccountDegradationTask(ctx, task)
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		combined = errors.Join(combined, s.stations.FinishNewAccountDegradationTask(saveCtx, task, status, reason, resultID, resultJSON))
		cancel()
		// A known zero-generation busy task may wait until a later tick, but must
		// not be re-claimed by this same tick's second iteration.
		if status == "pending" {
			break
		}
	}
	return combined
}

func (s *Service) runNewAccountDegradationTask(ctx context.Context, task storage.AccountDegradationTask) (status, reason string, resultID uint, resultJSON string) {
	allowed, reason, err := s.stations.NewAccountDegradationTaskAllowed(ctx, task)
	if err != nil {
		return "failed", "检查自动降智测试目标失败；未发送请求", 0, ""
	}
	if !allowed {
		return "skipped", reason, 0, ""
	}
	var template storage.AccountDegradationConfig
	if err := json.Unmarshal([]byte(task.TemplateJSON), &template); err != nil {
		return "failed", "自动降智任务模板无效；未发送请求", 0, ""
	}
	config := storage.DefaultNewAccountTestsConfig()
	config.DegradationEnabled = true
	config.Profiles = map[string]storage.NewAccountTestProfile{task.AccountPlatform: {DegradationEnabled: true, Degradation: template, Cache: storage.NewAccountCacheTemplate{Protocol: "auto", Rounds: 3}}}
	config, err = storage.NormalizeNewAccountTestsConfig(config)
	if err != nil {
		return "failed", "自动降智任务模板无效；未发送请求", 0, ""
	}
	template = config.Profiles[task.AccountPlatform].Degradation
	if template.Model != task.Model || template.Protocol != task.Protocol {
		return "failed", "自动降智任务模型快照不一致；未发送请求", 0, ""
	}
	release, ok := s.acquireGroupDegradationSlot()
	if !ok {
		return "pending", "并发池忙，确认未发送请求；等待下一轮", 0, ""
	}
	defer release()
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), accountDegradationRunTimeout)
	defer cancel()
	judge := ""
	if template.Method != "candy" {
		judge = template.JudgeModel
	}
	if ok, status, reason := s.newAccountModelsPreflight(runCtx, task.StationID, task.AccountExternalID, template.Model, judge); !ok {
		return status, reason, 0, ""
	}
	protocol, err := s.newAccountNativeProtocol(runCtx, task.StationID, task.AccountExternalID, task.AccountPlatform, template.Protocol)
	if errors.Is(err, ErrAccountCacheUnsupportedAccount) {
		return "skipped", "账号认证或平台类型已改变，不支持原生测试；未发送请求", 0, ""
	}
	if err != nil {
		return "failed", "读取指定账号原生测试配置失败；未发送请求", 0, ""
	}
	methods := []string{template.Method}
	if template.Method == "both" {
		methods = []string{"pelican", "candy"}
	}
	ids := []uint{}
	for _, method := range methods {
		if runCtx.Err() != nil {
			return "failed", "自动降智测试已达到运行时限；不会自动重试", resultID, resultJSON
		}
		claimed, claimErr := s.stations.ClaimAccountDegradation(runCtx, task.StationID, task.AccountExternalID, accountDegradationLease)
		if errors.Is(claimErr, storage.ErrGroupDegradationBusy) && len(ids) == 0 {
			return "pending", "账号测试忙，确认未发送请求；等待下一轮", 0, ""
		}
		if claimErr != nil {
			return "failed", "无法领取账号测试；为避免重复费用不会自动重试", resultID, resultJSON
		}
		runConfig := storage.GroupDegradationConfig{Enabled: true, Method: method, RunMethod: method, Model: template.Model, JudgeModel: template.JudgeModel, Effort: template.Effort, Protocol: protocol, HistoryLimit: template.HistoryLimit}
		result, runErr := s.runClaimedAccountDegradationInContext(runCtx, task.StationID, task.AccountExternalID, claimed, runConfig, "", template.HistoryLimit)
		if runErr != nil {
			return "failed", "自动降智测试结果保存失败；为避免重复费用不会自动重试", resultID, resultJSON
		}
		resultID = result.ID
		ids = append(ids, result.ID)
		raw, _ := json.Marshal(struct {
			ResultIDs []uint `json:"result_ids"`
		}{ids})
		resultJSON = string(raw)
		if result.Status == "error" {
			return "failed", "自动降智测试失败，详见测试历史；不会自动重试", resultID, resultJSON
		}
		if template.DisableOnDegraded && result.Status == "degraded" {
			if err := s.SetSchedulable(runCtx, task.StationID, task.AccountExternalID, false); err != nil {
				return "failed", "已检测到降智，但关闭账号调度失败；不会自动重试", resultID, resultJSON
			}
		}
	}
	return "completed", "", resultID, resultJSON
}
