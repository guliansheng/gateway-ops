package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// ChannelStatisticsErrorCategory is a bounded diagnostic vocabulary. Upstream
// text, URLs, credentials and SQL are never diagnostic labels.
type ChannelStatisticsErrorCategory string

const (
	ChannelStatisticsTimeout              ChannelStatisticsErrorCategory = "timeout"
	ChannelStatisticsCanceled             ChannelStatisticsErrorCategory = "canceled"
	ChannelStatisticsRateLimited          ChannelStatisticsErrorCategory = "rate_limited"
	ChannelStatisticsUpstreamError        ChannelStatisticsErrorCategory = "upstream_error"
	ChannelStatisticsInvalidResponse      ChannelStatisticsErrorCategory = "invalid_response"
	ChannelStatisticsMissingAmount        ChannelStatisticsErrorCategory = "missing_amount"
	ChannelStatisticsInvalidAmount        ChannelStatisticsErrorCategory = "invalid_amount"
	ChannelStatisticsLocalStorage         ChannelStatisticsErrorCategory = "local_storage"
	ChannelStatisticsInvalidInput         ChannelStatisticsErrorCategory = "invalid_input"
	ChannelStatisticsConfigurationChanged ChannelStatisticsErrorCategory = "configuration_changed"
)

type ChannelStatisticsErrorStage string

const (
	ChannelStatisticsStagePrepare      ChannelStatisticsErrorStage = "prepare"
	ChannelStatisticsStageQuery        ChannelStatisticsErrorStage = "query"
	ChannelStatisticsStageGate         ChannelStatisticsErrorStage = "gate"
	ChannelStatisticsStageRequest      ChannelStatisticsErrorStage = "request"
	ChannelStatisticsStageDecode       ChannelStatisticsErrorStage = "decode"
	ChannelStatisticsStageValidate     ChannelStatisticsErrorStage = "validate"
	ChannelStatisticsStageArchiveSave  ChannelStatisticsErrorStage = "archive_save"
	ChannelStatisticsStageLocalRead    ChannelStatisticsErrorStage = "local_read"
	ChannelStatisticsStageRevalidate   ChannelStatisticsErrorStage = "revalidate"
	ChannelStatisticsStageSnapshotSave ChannelStatisticsErrorStage = "snapshot_save"
)

type ChannelStatisticsRequestKind string

const (
	ChannelStatisticsRequestAccount   ChannelStatisticsRequestKind = "account"
	ChannelStatisticsRequestAggregate ChannelStatisticsRequestKind = "aggregate"
)

// ChannelStatisticsAmountField allows only known schema names, never a key
// supplied by an upstream response.
type ChannelStatisticsAmountField string

const (
	ChannelStatisticsFieldActualCost     ChannelStatisticsAmountField = "total_actual_cost"
	ChannelStatisticsFieldBaseCost       ChannelStatisticsAmountField = "total_cost"
	ChannelStatisticsFieldAccountCost    ChannelStatisticsAmountField = "total_account_cost"
	ChannelStatisticsFieldChannelCost    ChannelStatisticsAmountField = "channel_cost"
	ChannelStatisticsFieldChannelCharge  ChannelStatisticsAmountField = "channel_user_charge"
	ChannelStatisticsFieldTotalCharge    ChannelStatisticsAmountField = "total_user_charge"
	ChannelStatisticsFieldExcludedCharge ChannelStatisticsAmountField = "excluded_user_charge"
	ChannelStatisticsFieldConsumption    ChannelStatisticsAmountField = "consumption_amount"
	ChannelStatisticsFieldRecharge       ChannelStatisticsAmountField = "recharge_amount"
	ChannelStatisticsFieldMultiplier     ChannelStatisticsAmountField = "recharge_multiplier"
	ChannelStatisticsFieldLinkedIncome   ChannelStatisticsAmountField = "linked_income_amount"
)

// ChannelStatisticsErrorDetails contains only safe, finite diagnostic fields.
// Task counts describe the failing account or aggregate batch, not retries.
type ChannelStatisticsErrorDetails struct {
	Category            ChannelStatisticsErrorCategory `json:"category"`
	StationID           uint                           `json:"station_id,omitempty"`
	AccountID           *int64                         `json:"account_id,omitempty"`
	Stage               ChannelStatisticsErrorStage    `json:"stage"`
	RequestKind         ChannelStatisticsRequestKind   `json:"request_kind,omitempty"`
	HTTPStatus          int                            `json:"http_status,omitempty"`
	TaskCount           int                            `json:"task_count,omitempty"`
	StartedTaskCount    int                            `json:"started_task_count,omitempty"`
	CompletedTaskCount  int                            `json:"completed_task_count,omitempty"`
	SuccessfulTaskCount int                            `json:"successful_task_count,omitempty"`
	Elapsed             time.Duration                  `json:"elapsed,omitempty"`
	RetryAfter          time.Duration                  `json:"retry_after,omitempty"`
	Field               ChannelStatisticsAmountField   `json:"field,omitempty"`
}

// ChannelStatisticsError keeps its cause private. Unwrap preserves errors.Is/As
// (including context and HTTP 429) without interpolating that cause into Error.
// Use SafeDetails for logs instead of logging an error object or its cause.
type ChannelStatisticsError struct {
	ChannelStatisticsErrorDetails
	cause error
}

func NewChannelStatisticsError(details ChannelStatisticsErrorDetails, cause error) *ChannelStatisticsError {
	var previous *ChannelStatisticsError
	if errors.As(cause, &previous) {
		prior := previous.SafeDetails()
		if details.Category == "" {
			details.Category = prior.Category
		}
		if details.Stage == "" {
			details.Stage = prior.Stage
		}
		if details.HTTPStatus == 0 {
			details.HTTPStatus = prior.HTTPStatus
		}
		if details.RetryAfter == 0 {
			details.RetryAfter = prior.RetryAfter
		}
		if details.Field == "" {
			details.Field = prior.Field
		}
		if details.StationID == 0 {
			details.StationID = prior.StationID
		}
		if details.AccountID == nil {
			details.AccountID = prior.AccountID
		}
		if details.RequestKind == "" {
			details.RequestKind = prior.RequestKind
		}
		if details.TaskCount == 0 {
			details.TaskCount = prior.TaskCount
			details.StartedTaskCount = prior.StartedTaskCount
			details.CompletedTaskCount = prior.CompletedTaskCount
			details.SuccessfulTaskCount = prior.SuccessfulTaskCount
		}
		if details.Elapsed == 0 {
			details.Elapsed = prior.Elapsed
		}
	}
	if details.Category == "" {
		details.Category = channelStatisticsErrorCategory(cause)
	}
	var status remoteHTTPStatusError
	if details.HTTPStatus == 0 && errors.As(cause, &status) {
		details.HTTPStatus = int(status)
	}
	var limited *UpstreamRateLimitError
	if errors.As(cause, &limited) && details.RetryAfter == 0 {
		details.RetryAfter = limited.RetryAfter
	}
	err := &ChannelStatisticsError{ChannelStatisticsErrorDetails: details, cause: cause}
	err.ChannelStatisticsErrorDetails = err.SafeDetails()
	return err
}

func channelStatisticsErrorCategory(err error) ChannelStatisticsErrorCategory {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ChannelStatisticsTimeout
	case errors.Is(err, context.Canceled):
		return ChannelStatisticsCanceled
	case errors.Is(err, remoteHTTPStatusError(http.StatusTooManyRequests)):
		return ChannelStatisticsRateLimited
	case errors.Is(err, errMonitorInvalidResponse), errors.Is(err, errRemoteJSONResponseTooLarge):
		return ChannelStatisticsInvalidResponse
	}
	var syntax *json.SyntaxError
	var invalidType *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &invalidType) {
		return ChannelStatisticsInvalidResponse
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return ChannelStatisticsTimeout
	}
	return ChannelStatisticsUpstreamError
}

func (e *ChannelStatisticsError) SafeDetails() ChannelStatisticsErrorDetails {
	if e == nil {
		return ChannelStatisticsErrorDetails{Category: ChannelStatisticsUpstreamError, Stage: ChannelStatisticsStageValidate}
	}
	details := e.ChannelStatisticsErrorDetails
	switch details.Category {
	case ChannelStatisticsTimeout, ChannelStatisticsCanceled, ChannelStatisticsRateLimited, ChannelStatisticsUpstreamError,
		ChannelStatisticsInvalidResponse, ChannelStatisticsMissingAmount, ChannelStatisticsInvalidAmount,
		ChannelStatisticsLocalStorage, ChannelStatisticsInvalidInput, ChannelStatisticsConfigurationChanged:
	default:
		details.Category = ChannelStatisticsUpstreamError
	}
	switch details.Stage {
	case ChannelStatisticsStagePrepare, ChannelStatisticsStageQuery, ChannelStatisticsStageGate, ChannelStatisticsStageRequest,
		ChannelStatisticsStageDecode, ChannelStatisticsStageValidate, ChannelStatisticsStageArchiveSave,
		ChannelStatisticsStageLocalRead, ChannelStatisticsStageRevalidate, ChannelStatisticsStageSnapshotSave:
	default:
		details.Stage = ChannelStatisticsStageValidate
	}
	if details.RequestKind != ChannelStatisticsRequestAccount && details.RequestKind != ChannelStatisticsRequestAggregate {
		details.RequestKind = ""
	}
	switch details.Field {
	case ChannelStatisticsFieldActualCost, ChannelStatisticsFieldBaseCost, ChannelStatisticsFieldAccountCost,
		ChannelStatisticsFieldChannelCost, ChannelStatisticsFieldChannelCharge, ChannelStatisticsFieldTotalCharge,
		ChannelStatisticsFieldExcludedCharge, ChannelStatisticsFieldConsumption, ChannelStatisticsFieldRecharge,
		ChannelStatisticsFieldMultiplier, ChannelStatisticsFieldLinkedIncome:
	default:
		details.Field = ""
	}
	if details.HTTPStatus < 100 || details.HTTPStatus > 599 {
		details.HTTPStatus = 0
	}
	if details.AccountID != nil {
		id := *details.AccountID
		if id > 0 {
			details.AccountID = &id
		} else {
			details.AccountID = nil
		}
	}
	details.TaskCount = max(0, details.TaskCount)
	details.StartedTaskCount = min(details.TaskCount, max(0, details.StartedTaskCount))
	details.CompletedTaskCount = min(details.StartedTaskCount, max(0, details.CompletedTaskCount))
	details.SuccessfulTaskCount = min(details.CompletedTaskCount, max(0, details.SuccessfulTaskCount))
	details.Elapsed = max(0, details.Elapsed)
	details.RetryAfter = max(0, min(details.RetryAfter, 5*time.Minute))
	return details
}

func (e *ChannelStatisticsError) Error() string {
	details := e.SafeDetails()
	return fmt.Sprintf("channel statistics failed: category=%s stage=%s request=%s station_id=%d http_status=%d field=%s",
		details.Category, details.Stage, details.RequestKind, details.StationID, details.HTTPStatus, details.Field)
}

// Even diagnostic formatting must not print the private cause's struct fields.
func (e *ChannelStatisticsError) Format(state fmt.State, verb rune) {
	if verb == 'q' {
		fmt.Fprintf(state, "%q", e.Error())
		return
	}
	fmt.Fprint(state, e.Error())
}

func (e *ChannelStatisticsError) MarshalJSON() ([]byte, error) { return json.Marshal(e.SafeDetails()) }

func (e *ChannelStatisticsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// Preserve the existing collector/preparation sentinels for internal callers.
func (e *ChannelStatisticsError) Is(target error) bool {
	if e == nil {
		return false
	}
	if e.Stage == ChannelStatisticsStagePrepare {
		return target == errChannelStatisticsPrepare
	}
	return target == errChannelStatisticsCollect
}
