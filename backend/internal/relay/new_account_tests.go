package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func (s *Service) NewAccountTestsConfig(ctx context.Context, stationID uint) (storage.NewAccountTestsConfig, error) {
	return s.stations.NewAccountTestsConfig(ctx, stationID)
}
func (s *Service) SaveNewAccountTestsConfig(ctx context.Context, stationID uint, c storage.NewAccountTestsConfig) (storage.NewAccountTestsConfig, error) {
	return s.stations.SaveNewAccountTestsConfig(ctx, stationID, c)
}

// NewAccountTestsStatus is a read-only summary for one shared station poll.
func (s *Service) NewAccountTestsStatus(ctx context.Context, stationID uint) (map[string]storage.NewAccountTestStatus, error) {
	return s.stations.NewAccountTestsStatus(ctx, stationID)
}

type NewAccountCacheView struct {
	storage.AccountCacheTask
	Result *AccountCacheProbeResult `json:"result"`
}

func (s *Service) LatestNewAccountCacheResult(ctx context.Context, stationID uint, accountID int64) (*NewAccountCacheView, error) {
	task, err := s.stations.LatestNewAccountCacheTask(ctx, stationID, accountID)
	if err != nil || task == nil {
		return nil, err
	}
	view := &NewAccountCacheView{AccountCacheTask: *task}
	if task.ResultJSON != "" {
		var result AccountCacheProbeResult
		if err := json.Unmarshal([]byte(task.ResultJSON), &result); err != nil {
			return nil, errors.New("读取自动缓存测试结果失败")
		}
		view.Result = &result
	}
	return view, nil
}

// At most two jobs per minute/tick, sequentially. Never spawn an account-sized
// goroutine fan-out, never reclaim a running task after a crash. The existing
// RunAccountCacheProbe fixed pool and 3–5-round conversation/native-usage semantics apply.
func (s *Service) RunDueNewAccountCacheTests(ctx context.Context) error {
	if !s.newAccountCacheMu.TryLock() {
		return nil
	}
	defer s.newAccountCacheMu.Unlock()
	tasks, err := s.stations.ClaimNewAccountCacheTasks(ctx, 2)
	if err != nil {
		return err
	}
	var combined error
	for _, task := range tasks {
		allowed, reason, checkErr := s.stations.NewAccountCacheTaskAllowed(ctx, task)
		status, resultJSON := "skipped", ""
		if checkErr != nil {
			status = "failed"
			reason = "检查自动缓存测试目标失败；未发送请求"
		} else if allowed {
			// Fast, zero-request busy path; the executor acquires again atomically
			// after preflight so this hint cannot bypass its concurrency guard.
			release, available := s.acquireGroupDegradationSlot()
			if !available {
				status, reason, resultJSON = automaticCacheOutcome(AccountCacheProbeResult{}, ErrAccountCacheProbeBusy)
			} else {
				release()
				modelOK, modelStatus, modelReason := s.newAccountModelsPreflight(ctx, task.StationID, task.AccountExternalID, task.Model, "")
				if !modelOK {
					status, reason = modelStatus, modelReason
				} else {
					protocol, protocolErr := s.newAccountNativeProtocol(ctx, task.StationID, task.AccountExternalID, task.AccountPlatform, task.Protocol)
					if errors.Is(protocolErr, ErrAccountCacheUnsupportedAccount) {
						status, reason = "skipped", "账号认证或平台类型已改变；未发送请求"
					} else if protocolErr != nil {
						status, reason = "failed", "读取指定账号原生测试配置失败；未发送请求"
					} else {
						rounds := task.Rounds
						if rounds == 0 {
							rounds = 3
						} // Legacy budget, never an unbounded default.
						result, runErr := s.RunAccountCacheProbe(ctx, task.StationID, task.AccountExternalID, task.Model, protocol, rounds)
						status, reason, resultJSON = automaticCacheOutcome(result, runErr)
					}
				}
			}
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		combined = errors.Join(combined, s.stations.FinishNewAccountCacheTask(saveCtx, task, status, reason, resultJSON))
		cancel()
	}
	return combined
}

// Never persist arbitrary executor error strings (may contain admin/provider
// metadata). Successful probe result fields are already sanitized at the wire
// boundary; no prompts, raw responses, headers or credentials are persisted.
func automaticCacheOutcome(result AccountCacheProbeResult, err error) (status, reason, resultJSON string) {
	switch {
	case errors.Is(err, ErrAccountCacheProbeBusy):
		return "pending", "并发池忙，确认未发送请求；等待下一轮", ""
	case errors.Is(err, ErrAccountCacheUnsupportedAccount):
		return "skipped", "当前缓存测试不支持该账号类型；未发送请求", ""
	case errors.Is(err, ErrAccountModelNotAvailable):
		return "skipped", "所选模型已不在该账号可用模型列表中；未发送请求", ""
	case errors.Is(err, ErrAccountModelsLookupFailed):
		return "failed", "读取账号模型列表失败，无法确认模型权限；未发送请求", ""
	case err != nil:
		return "failed", "自动缓存测试失败；为避免重复费用不会自动重试", ""
	}
	raw, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		return "failed", "保存自动缓存测试结果失败；不会自动重试", ""
	}
	return "completed", "", string(raw)
}
