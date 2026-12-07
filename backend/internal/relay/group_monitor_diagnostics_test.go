package relay

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	monitorDiagnosticBaseURL = "https://fixture-scan-user-secret:fixture-scan-password-secret@fixture-scan-host-secret.invalid/fixture-scan-path-secret"
	monitorDiagnosticKey     = "fixture-scan-api-key-secret"
)

// A custom transport handles every request; no upstream, database, or local
// listener is used. Sentinel values exercise the real page decoder and logger.
func monitorDiagnosticService(t *testing.T, buffer *bytes.Buffer, transport degradationTestTransport) *Service {
	t.Helper()
	service := NewService(nil, nil)
	service.adminReadInterval = time.Nanosecond
	service.client = &http.Client{Transport: transport}
	if buffer != nil {
		service.SetAdminReadLogger(slog.New(slog.NewJSONHandler(buffer, nil)))
	}
	t.Cleanup(service.StopMonitorBackgroundWork)
	return service
}

func monitorDiagnosticResponse(value any) (*http.Response, error) {
	body, err := json.Marshal(map[string]any{"code": 0, "data": value})
	if err != nil {
		return nil, err
	}
	return monitorDiagnosticRawResponse(string(body)), nil
}

func monitorDiagnosticRawResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Private": {"fixture-scan-response-header-secret"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func monitorDiagnosticPageNumber(request *http.Request, kind monitorFetchKind) (int, error) {
	path := "/fixture-scan-path-secret/api/v1/admin/usage"
	if kind == monitorFetchErrors {
		path = "/fixture-scan-path-secret/api/v1/admin/ops/request-errors"
	}
	if request.URL.Path != path || request.Header.Get("x-api-key") != monitorDiagnosticKey || request.URL.Query().Has("group_id") {
		return 0, errors.New("fixture-scan-request-contract-secret")
	}
	return strconv.Atoi(request.URL.Query().Get("page"))
}

func monitorDiagnosticUsage(id int64, at time.Time) remoteUsage {
	return remoteUsage{
		ID: id, GroupID: 1, CreatedAt: at.Format(time.RFC3339Nano),
		RequestID: fmt.Sprintf("fixture-scan-request-id-secret-%d", id), ClientRequestID: fmt.Sprintf("fixture-scan-client-request-id-secret-%d", id),
		Model: "fixture-scan-model-secret", AccountName: "fixture-scan-account-secret", UserEmail: "fixture-scan-email-secret@example.invalid",
		Stream: true, InputTokens: 2000, CacheReadTokens: 18000, FirstTokenMS: 123,
	}
}

func monitorDiagnosticRecord(t *testing.T, buffer *bytes.Buffer) map[string]any {
	t.Helper()
	for _, forbidden := range []string{
		"fixture-scan-", "https://", "http://", "x-api-key", "Authorization", "X-Private",
		"request_id", "client_request_id", "upstream payload", "context deadline exceeded",
	} {
		if strings.Contains(buffer.String(), forbidden) {
			t.Fatalf("shared-scan diagnostic exposed forbidden fixture text %q", forbidden)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(buffer.Bytes()))
	var record map[string]any
	if err := decoder.Decode(&record); err != nil {
		t.Fatalf("missing or invalid shared-scan JSON diagnostic: %v", err)
	}
	var extra map[string]any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		t.Fatalf("one scan must emit exactly one summary, extra=%v err=%v", extra, err)
	}
	if record["msg"] != "relay monitor shared scan finished" || record["level"] != "INFO" {
		t.Fatalf("unexpected shared-scan log identity: %+v", record)
	}
	source, ok := record["source_ref"].(string)
	if !ok || len(source) != 12 || source != monitorSourceKey(monitorDiagnosticBaseURL, monitorDiagnosticKey)[:12] {
		t.Fatalf("source_ref is not the expected bounded opaque reference: %v", record["source_ref"])
	}
	if _, err := hex.DecodeString(source); err != nil {
		t.Fatal("source_ref is not a hex digest")
	}
	if elapsed, ok := record["elapsed_ms"].(float64); !ok || elapsed < 0 {
		t.Fatalf("invalid elapsed time: %v", record["elapsed_ms"])
	}
	// Additional bounded diagnostics (e.g. admission/HTTP durations) may be
	// added without changing this contract. Do not lock the complete field set.
	for _, field := range []string{"url", "endpoint", "api_key", "key", "request", "payload", "error", "err"} {
		if _, exists := record[field]; exists {
			t.Fatalf("shared-scan summary contains raw/private field %q", field)
		}
	}
	return record
}

func monitorDiagnosticWantFields(t *testing.T, record map[string]any, kind string, background bool, pages, rows, events int, issue string, since, until, oldest time.Time) {
	t.Helper()
	for field, want := range map[string]any{
		"kind": kind, "background": background, "pages": float64(pages), "rows": float64(rows), "events": float64(events), "issue": issue,
	} {
		if got := record[field]; got != want {
			t.Errorf("diagnostic %s=%v, want %v", field, got, want)
		}
	}
	for field, want := range map[string]time.Time{"window_start": since, "window_end": until, "oldest_row": oldest} {
		text, ok := record[field].(string)
		got, err := time.Parse(time.RFC3339Nano, text)
		if !ok || err != nil || !got.Equal(want) {
			t.Errorf("diagnostic %s=%v, want %s", field, record[field], want.Format(time.RFC3339Nano))
		}
	}
}

func TestMonitorDiagnosticsSuccessfulSharedScan(t *testing.T) {
	until := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	since := until.Add(-90 * time.Minute)
	for _, kind := range []monitorFetchKind{monitorFetchUsage, monitorFetchErrors} {
		name := "usage"
		if kind == monitorFetchErrors {
			name = "request_errors"
		}
		t.Run(name, func(t *testing.T) {
			var buffer bytes.Buffer
			var reads atomic.Int32
			service := monitorDiagnosticService(t, &buffer, degradationTestTransport(func(request *http.Request) (*http.Response, error) {
				reads.Add(1)
				pageNumber, err := monitorDiagnosticPageNumber(request, kind)
				if err != nil {
					return nil, err
				}
				if pageNumber < 1 || pageNumber > 2 {
					return nil, errors.New("fixture-scan-unexpected-page-secret")
				}
				if kind == monitorFetchUsage {
					items := []remoteUsage{monitorDiagnosticUsage(1, until.Add(time.Second)), monitorDiagnosticUsage(2, until.Add(-time.Minute))}
					if pageNumber == 2 {
						items = []remoteUsage{monitorDiagnosticUsage(3, until.Add(-2*time.Minute)), monitorDiagnosticUsage(4, since.Add(-time.Second))}
					}
					return monitorDiagnosticResponse(remoteUsagePage{Items: items, Total: 4, Page: pageNumber, Pages: 2, PageSize: 2})
				}
				items := []remoteRequestError{
					{ID: 1, GroupID: 1, CreatedAt: until.Add(time.Second).Format(time.RFC3339Nano), ErrorOwner: "provider", StatusCode: 500, Message: "fixture-scan-upstream-payload-secret", RequestID: "fixture-scan-error-request-secret-1"},
					{ID: 2, GroupID: 1, CreatedAt: until.Add(-time.Minute).Format(time.RFC3339Nano), ErrorOwner: "provider", StatusCode: 500, Message: "fixture-scan-upstream-payload-secret", RequestID: "fixture-scan-error-request-secret-2"},
				}
				if pageNumber == 2 {
					items = []remoteRequestError{
						{ID: 3, GroupID: 1, CreatedAt: until.Add(-2 * time.Minute).Format(time.RFC3339Nano), ErrorOwner: "provider", StatusCode: 500, Message: "Recovered upstream error fixture-scan-recovered-secret", ClientRequestID: "fixture-scan-error-client-request-secret"},
						{ID: 4, GroupID: 1, CreatedAt: since.Add(-time.Second).Format(time.RFC3339Nano), ErrorOwner: "provider", StatusCode: 500, Message: "fixture-scan-upstream-payload-secret"},
					}
				}
				return monitorDiagnosticResponse(remoteRequestErrorPage{Items: items, Total: 4, Page: pageNumber, Pages: 2, PageSize: 2})
			}))
			background := kind == monitorFetchUsage
			ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, background)
			events, err := service.fetchMonitorInterval(ctx, monitorDiagnosticBaseURL, monitorDiagnosticKey, monitorAllGroups, kind, since, until)
			wantEvents := 2
			if kind == monitorFetchErrors {
				wantEvents = 1
			}
			if err != nil || len(events) != wantEvents || reads.Load() != 2 {
				t.Fatalf("shared scan result: events=%d requests=%d err=%v", len(events), reads.Load(), err)
			}
			record := monitorDiagnosticRecord(t, &buffer)
			monitorDiagnosticWantFields(t, record, name, background, 2, 4, wantEvents, "none", since, until, since.Add(-time.Second))
		})
	}
}

func TestMonitorDiagnosticsPartialSharedScan(t *testing.T) {
	until := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	since := until.Add(-90 * time.Minute)
	oldest := until.Add(-time.Minute)
	for _, test := range []struct {
		name       string
		issue      string
		wantRows   int
		wantReads  int32
		wantErr    error
		secondPage func() (*http.Response, error)
	}{
		{
			name: "transport timeout after a validated page", issue: "timeout", wantRows: 1, wantReads: 3, wantErr: context.DeadlineExceeded,
			secondPage: func() (*http.Response, error) {
				return nil, fmt.Errorf("fixture-scan-raw-network-error-secret: %w", context.DeadlineExceeded)
			},
		},
		{
			name: "invalid timestamp keeps fetched count", issue: "invalid_response", wantRows: 2, wantReads: 2, wantErr: errMonitorInvalidResponse,
			secondPage: func() (*http.Response, error) {
				item := monitorDiagnosticUsage(2, until.Add(-2*time.Minute))
				item.CreatedAt = "fixture-scan-invalid-timestamp-secret"
				return monitorDiagnosticResponse(remoteUsagePage{Items: []remoteUsage{item}, Total: 2, Page: 2, Pages: 2, PageSize: 1})
			},
		},
		{
			name: "invalid JSON keeps validated count", issue: "invalid_response", wantRows: 1, wantReads: 2,
			secondPage: func() (*http.Response, error) {
				return monitorDiagnosticRawResponse(`{"code":0,"message":"fixture-scan-json-payload-secret","data":{"items":`), nil
			},
		},
		{
			name: "upstream message never becomes log detail", issue: "upstream_error", wantRows: 1, wantReads: 2,
			secondPage: func() (*http.Response, error) {
				return monitorDiagnosticRawResponse(`{"code":1,"message":"fixture-scan-raw-upstream-error-secret","data":{"items":[]}}`), nil
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var buffer bytes.Buffer
			var reads atomic.Int32
			service := monitorDiagnosticService(t, &buffer, degradationTestTransport(func(request *http.Request) (*http.Response, error) {
				reads.Add(1)
				pageNumber, err := monitorDiagnosticPageNumber(request, monitorFetchUsage)
				if err != nil {
					return nil, err
				}
				if pageNumber == 1 {
					return monitorDiagnosticResponse(remoteUsagePage{Items: []remoteUsage{monitorDiagnosticUsage(1, oldest)}, Total: 2, Page: 1, Pages: 2, PageSize: 1})
				}
				if pageNumber != 2 {
					return nil, errors.New("fixture-scan-unexpected-page-secret")
				}
				return test.secondPage()
			}))
			ctx := context.WithValue(context.Background(), monitorBackgroundCollectionKey{}, true)
			events, err := service.fetchMonitorInterval(ctx, monitorDiagnosticBaseURL, monitorDiagnosticKey, monitorAllGroups, monitorFetchUsage, since, until)
			if err == nil || monitorCollectionIssue(err) != test.issue || (test.wantErr != nil && !errors.Is(err, test.wantErr)) {
				t.Fatalf("partial scan returned incorrect error: %v", err)
			}
			if len(events) != 1 || reads.Load() != test.wantReads {
				t.Fatalf("partial scan lost validated events or retried unexpectedly: events=%d requests=%d", len(events), reads.Load())
			}
			if events[0].rowID != 1 || !events[0].createdAt.Equal(oldest) {
				t.Fatal("partial scan did not preserve the original validated event")
			}
			record := monitorDiagnosticRecord(t, &buffer)
			monitorDiagnosticWantFields(t, record, "usage", true, 2, test.wantRows, 1, test.issue, since, until, oldest)
		})
	}
}

func TestMonitorDiagnosticsEmptySharedScan(t *testing.T) {
	var buffer bytes.Buffer
	service := monitorDiagnosticService(t, &buffer, degradationTestTransport(func(request *http.Request) (*http.Response, error) {
		if _, err := monitorDiagnosticPageNumber(request, monitorFetchUsage); err != nil {
			return nil, err
		}
		return monitorDiagnosticResponse(remoteUsagePage{Items: []remoteUsage{}, Page: 1, Pages: 1})
	}))
	until := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	since := until.Add(-90 * time.Minute)
	events, err := service.fetchMonitorInterval(context.Background(), monitorDiagnosticBaseURL, monitorDiagnosticKey, monitorAllGroups, monitorFetchUsage, since, until)
	if err != nil || len(events) != 0 {
		t.Fatalf("empty scan result: events=%d err=%v", len(events), err)
	}
	record := monitorDiagnosticRecord(t, &buffer)
	monitorDiagnosticWantFields(t, record, "usage", false, 1, 0, 0, "none", since, until, time.Time{})
}

func TestMonitorDiagnosticsOnlyLogSharedScansWithLogger(t *testing.T) {
	for _, test := range []struct {
		name    string
		groupID int64
		logger  bool
	}{
		{name: "scoped fallback stays quiet", groupID: 7, logger: true},
		{name: "nil logger is optional", groupID: monitorAllGroups},
	} {
		t.Run(test.name, func(t *testing.T) {
			var buffer bytes.Buffer
			var output *bytes.Buffer
			if test.logger {
				output = &buffer
			}
			var reads atomic.Int32
			service := monitorDiagnosticService(t, output, degradationTestTransport(func(request *http.Request) (*http.Response, error) {
				reads.Add(1)
				wantGroup := ""
				if test.groupID != monitorAllGroups {
					wantGroup = strconv.FormatInt(test.groupID, 10)
				}
				if request.URL.Query().Get("group_id") != wantGroup {
					return nil, errors.New("fixture-scan-group-scope-secret")
				}
				return monitorDiagnosticResponse(remoteUsagePage{Items: []remoteUsage{}, Page: 1, Pages: 1})
			}))
			until := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			_, err := service.fetchMonitorInterval(context.Background(), monitorDiagnosticBaseURL, monitorDiagnosticKey, test.groupID, monitorFetchUsage, until.Add(-90*time.Minute), until)
			if err != nil || reads.Load() != 1 {
				t.Fatalf("quiet scan result: requests=%d err=%v", reads.Load(), err)
			}
			if buffer.Len() != 0 {
				t.Fatal("non-shared scan unexpectedly emitted a shared diagnostic")
			}
		})
	}
}
