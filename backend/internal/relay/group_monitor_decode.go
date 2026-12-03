package relay

import (
	"encoding/json"
)

// Monitoring needs request identity, timing and cache counters only. In
// particular, do not materialize account credentials, users or nested hydrated
// entities from the multi-megabyte admin usage response.
type monitorRemoteUsage struct {
	ID                    int64             `json:"id"`
	GroupID               int64             `json:"group_id"`
	RequestID             string            `json:"request_id"`
	ClientRequestID       string            `json:"client_request_id"`
	CreatedAt             string            `json:"created_at"`
	Model                 string            `json:"model"`
	RequestedModel        string            `json:"requested_model"`
	RequestType           remoteRequestType `json:"request_type"`
	Stream                bool              `json:"stream"`
	FirstTokenMS          int64             `json:"first_token_ms"`
	DurationMS            int64             `json:"duration_ms"`
	InputTokens           int64             `json:"input_tokens"`
	CacheReadTokens       int64             `json:"cache_read_tokens"`
	CacheCreationTokens   int64             `json:"cache_creation_tokens"`
	CacheCreation5mTokens int64             `json:"cache_creation_5m_tokens"`
	CacheCreation1hTokens int64             `json:"cache_creation_1h_tokens"`
}

func (item monitorRemoteUsage) usage() remoteUsage {
	return remoteUsage{
		ID: item.ID, GroupID: item.GroupID, RequestID: item.RequestID, ClientRequestID: item.ClientRequestID,
		CreatedAt: item.CreatedAt, Model: item.Model, RequestedModel: item.RequestedModel,
		RequestType: item.RequestType, Stream: item.Stream, FirstTokenMS: item.FirstTokenMS, DurationMS: item.DurationMS,
		InputTokens: item.InputTokens, CacheReadTokens: item.CacheReadTokens, CacheCreationTokens: item.CacheCreationTokens,
		CacheCreation5mTokens: item.CacheCreation5mTokens, CacheCreation1hTokens: item.CacheCreation1hTokens,
	}
}

type monitorPageItems[T any] struct {
	values  []T
	present bool
}

func (items *monitorPageItems[T]) UnmarshalJSON(data []byte) error {
	items.present = true
	// An explicit null is compatible with an upstream nil slice. A missing
	// items property is different: it must never establish complete coverage.
	return json.Unmarshal(data, &items.values)
}

type monitorRemotePage[T any] struct {
	Items    monitorPageItems[T] `json:"items"`
	Total    int                 `json:"total"`
	Page     int                 `json:"page"`
	Pages    int                 `json:"pages"`
	PageSize int                 `json:"page_size"`
	resumed  bool
}

func (page *monitorRemotePage[T]) monitorPageValid() bool { return page.Items.present }
func (page *monitorRemotePage[T]) monitorPageSetResumed() { page.resumed = true }

type monitorPageResponse interface {
	monitorPageValid() bool
}
