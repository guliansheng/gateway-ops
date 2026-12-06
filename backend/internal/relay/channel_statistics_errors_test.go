package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func statisticsAssertSafeError(t *testing.T, err error, forbidden ...string) *ChannelStatisticsError {
	t.Helper()
	if err == nil {
		t.Fatal("expected typed error")
	}
	var failure *ChannelStatisticsError
	if !errors.As(err, &failure) {
		t.Fatalf("expected ChannelStatisticsError, got %T", err)
	}
	body, marshalErr := json.Marshal(failure)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	for _, rendered := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err), fmt.Sprintf("%q", err), string(body)} {
		for _, secret := range forbidden {
			if strings.Contains(rendered, secret) {
				t.Fatalf("unsafe error formatting includes forbidden fixture text %q", secret)
			}
		}
	}
	return failure
}

// Six distinct sources allow real simultaneous requests even when the parent
// adds a per-source budget. All five canceled siblings finish before returning.
func TestChannelStatisticsErrorFirstFailureSurvivesCanceledSiblings(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			allStarted := make(chan struct{})
			var started, canceled, aggregates atomic.Int32
			var once sync.Once
			inputs := statisticsTestInputs("")
			inputs.stations = nil
			for i := uint(1); i <= 6; i++ {
				stationID := i
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("account_id") == "" {
						aggregates.Add(1)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if started.Add(1) == 6 {
						once.Do(func() { close(allStarted) })
					}
					if stationID == 3 {
						select {
						case <-allStarted:
						case <-r.Context().Done():
							return
						}
						w.Header().Set("Retry-After", "7")
						w.WriteHeader(status)
						io.WriteString(w, `{"message":"fixture-upstream-secret","key":"fixture-body-key"}`)
						return
					}
					<-r.Context().Done()
					canceled.Add(1)
				}))
				t.Cleanup(server.Close)
				account := statisticsTestAccount(8)
				account.RelayStationID = stationID
				inputs.stations = append(inputs.stations, channelStatisticsStation{
					id: stationID, baseURL: server.URL, apiKey: "fixture-private-key", accounts: []storage.RelayAccount{account},
				})
			}
			service := NewService(nil, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			since := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
			usage, err := service.CollectChannelStatistics(ctx, inputs, since, since.Add(time.Hour))
			failure := statisticsAssertSafeError(t, err, "fixture-upstream-secret", "fixture-body-key", "fixture-private-key", "http://")
			details := failure.SafeDetails()
			category := ChannelStatisticsUpstreamError
			if status == http.StatusTooManyRequests {
				category = ChannelStatisticsRateLimited
				var limited *UpstreamRateLimitError
				if !errors.As(err, &limited) || limited.RetryAfter <= 0 || !errors.Is(err, remoteHTTPStatusError(status)) {
					t.Fatal("HTTP 429 behavior lost through typed wrapper")
				}
				if details.RetryAfter < 6*time.Second || details.RetryAfter > 7*time.Second {
					t.Fatalf("unexpected bounded RetryAfter: %v", details.RetryAfter)
				}
			}
			if details.Category != category || details.Stage != ChannelStatisticsStageRequest || details.HTTPStatus != status ||
				details.StationID != 3 || details.AccountID == nil || *details.AccountID != 8 || details.RequestKind != ChannelStatisticsRequestAccount {
				t.Fatalf("triggering failure was replaced by a sibling: %+v", details)
			}
			if details.TaskCount != 6 || details.StartedTaskCount != 6 || details.CompletedTaskCount != 6 || details.SuccessfulTaskCount != 0 || details.Elapsed <= 0 {
				t.Fatalf("bad batch diagnostic counts: %+v", details)
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errChannelStatisticsCollect) {
				t.Fatal("cancellation replaced real HTTP failure or collector sentinel was lost")
			}
			if usage.Channels[1].Complete || aggregates.Load() != 0 || len(service.monitorPageSlots) != 0 {
				t.Fatal("failed accounts published a complete result, fetched totals or leaked shared slots")
			}
			deadline := time.After(time.Second)
			for canceled.Load() != 5 {
				select {
				case <-deadline:
					t.Fatalf("canceled HTTP fixture handlers not joined: %d", canceled.Load())
				default:
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
}

func TestChannelStatisticsErrorSafeClassificationAndAmounts(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		payload  string
		category ChannelStatisticsErrorCategory
		field    ChannelStatisticsAmountField
	}{
		{"http_503", 503, `{"message":"fixture-upstream-secret"}`, ChannelStatisticsUpstreamError, ""},
		{"envelope_error", 200, `{"code":17,"message":"fixture-upstream-secret","data":null}`, ChannelStatisticsUpstreamError, ""},
		{"syntax", 200, `{"message":"fixture-upstream-secret","data":`, ChannelStatisticsInvalidResponse, ""},
		{"missing_data", 200, `{"code":0,"message":"fixture-upstream-secret"}`, ChannelStatisticsInvalidResponse, ""},
		{"missing_amount", 200, `{"code":0,"data":{}}`, ChannelStatisticsMissingAmount, ChannelStatisticsFieldActualCost},
		{"null_amount", 200, `{"code":0,"data":{"total_actual_cost":null}}`, ChannelStatisticsMissingAmount, ChannelStatisticsFieldActualCost},
		{"invalid_amount", 200, `{"code":0,"data":{"total_actual_cost":"fixture-upstream-secret"}}`, ChannelStatisticsInvalidAmount, ChannelStatisticsFieldActualCost},
		{"negative_amount", 200, `{"code":0,"data":{"total_actual_cost":-1}}`, ChannelStatisticsInvalidAmount, ChannelStatisticsFieldActualCost},
		{"overflow_amount", 200, `{"code":0,"data":{"total_actual_cost":1e999}}`, ChannelStatisticsInvalidAmount, ChannelStatisticsFieldActualCost},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.payload)
			}))
			defer server.Close()
			service := NewService(nil, nil)
			since := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
			usage, err := service.CollectChannelStatistics(context.Background(), statisticsTestInputs(server.URL), since, since.Add(time.Hour))
			failure := statisticsAssertSafeError(t, err, "fixture-upstream-secret", "fixture-private-key", server.URL)
			details := failure.SafeDetails()
			if details.Category != tc.category || details.Field != tc.field || details.HTTPStatus != tc.status || details.StationID != 1 ||
				details.RequestKind != ChannelStatisticsRequestAggregate || details.AccountID != nil || details.TaskCount != 1 || details.CompletedTaskCount != 1 {
				t.Fatalf("incorrect classification/details: %+v", details)
			}
			if usage.Channels[1].Complete {
				t.Fatal("invalid amount/response published complete result")
			}
		})
	}
}

func TestChannelStatisticsErrorArchiveSaveIsLocalStorage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"code":0,"data":{"total_actual_cost":10,"total_cost":5,"total_account_cost":5}}`)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	raw := errors.New("fixture-SQL-secret INSERT INTO account_usage_archives credentials=fixture-private-key")
	store := &memoryAccountFinancialStore{saveErr: raw}
	service.accountFinancialStore = store
	since := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	usage, err := service.CollectChannelStatistics(context.Background(), statisticsTestInputs(server.URL, statisticsTestAccount(8)), since, since.Add(time.Hour))
	failure := statisticsAssertSafeError(t, err, "fixture-SQL-secret", "INSERT INTO", "fixture-private-key", server.URL)
	if failure.SafeDetails().Category != ChannelStatisticsLocalStorage || failure.SafeDetails().Stage != ChannelStatisticsStageArchiveSave || !errors.Is(err, raw) || !errors.Is(err, errChannelStatisticsCollect) {
		t.Fatalf("unsafe archive failure classification: %+v", failure.SafeDetails())
	}
	if usage.Channels[1].Complete || store.saveCalls != 1 || len(store.archives) != 0 || store.listArchiveCalls != 0 {
		t.Fatal("archive save failure published or reused an older archive")
	}
}

func TestChannelStatisticsErrorContextIsAndDetailsWhitelist(t *testing.T) {
	for _, raw := range []error{context.Canceled, context.DeadlineExceeded, fmt.Errorf("fixture-secret: %w", context.DeadlineExceeded)} {
		failure := NewChannelStatisticsError(ChannelStatisticsErrorDetails{
			Category: "fixture-secret", Stage: "fixture-secret", RequestKind: "fixture-secret", Field: "fixture-secret", HTTPStatus: 1234,
			TaskCount: 2, StartedTaskCount: 8, CompletedTaskCount: 9, SuccessfulTaskCount: 10, RetryAfter: 9 * time.Hour,
		}, raw)
		statisticsAssertSafeError(t, failure, "fixture-secret")
		details := failure.SafeDetails()
		if details.Stage != ChannelStatisticsStageValidate || details.Field != "" || details.RequestKind != "" || details.HTTPStatus != 0 ||
			details.StartedTaskCount != 2 || details.CompletedTaskCount != 2 || details.SuccessfulTaskCount != 2 || details.RetryAfter != 5*time.Minute {
			t.Fatalf("unbounded labels/counts: %+v", details)
		}
		if !errors.Is(failure, raw) {
			t.Fatal("wrapped cause errors.Is behavior lost")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	usage, err := NewService(nil, nil).CollectChannelStatistics(ctx, statisticsTestInputs("http://fixture-url-secret"), time.Time{}, time.Now())
	failure := statisticsAssertSafeError(t, err, "fixture-url-secret")
	if !errors.Is(err, context.Canceled) || failure.SafeDetails().Category != ChannelStatisticsCanceled || usage.Channels[1].Complete {
		t.Fatal("cancellation behavior lost")
	}
}
