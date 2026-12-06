package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type statisticsRetryTransport struct {
	base        http.RoundTripper
	quotaClosed chan struct{}
	once        sync.Once
}

func (rt *statisticsRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := rt.base.RoundTrip(req)
	if err == nil && response.StatusCode == http.StatusTooManyRequests {
		response.Body = &statisticsRetryBody{ReadCloser: response.Body, closed: func() {
			rt.once.Do(func() { close(rt.quotaClosed) })
		}}
	}
	return response, err
}

type statisticsRetryBody struct {
	io.ReadCloser
	closed func()
}

func (body *statisticsRetryBody) Close() error {
	err := body.ReadCloser.Close()
	body.closed()
	return err
}

func TestChannelStatisticsRetry429KeepsCompletedAccounts(t *testing.T) {
	var mu sync.Mutex
	requests := make(map[string]int)
	completedFirst := make(chan struct{})
	var completedOnce sync.Once
	var retryBefore time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("account_id")
		mu.Lock()
		requests[id]++
		count := requests[id]
		mu.Unlock()
		switch id {
		case "11":
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":1,"total_cost":2,"total_account_cost":3}}`)
			completedOnce.Do(func() { close(completedFirst) })
		case "12":
			if count == 1 {
				select {
				case <-completedFirst:
				case <-r.Context().Done():
					return
				}
				mu.Lock()
				retryBefore = time.Now().Add(time.Second)
				mu.Unlock()
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			mu.Lock()
			notBefore := retryBefore
			mu.Unlock()
			if time.Now().Before(notBefore) {
				t.Error("retried account before the upstream cooldown ended")
			}
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":2,"total_cost":4,"total_account_cost":6}}`)
		case "":
			io.WriteString(w, `{"code":0,"data":{"total_actual_cost":10}}`)
		default:
			t.Errorf("unexpected account %q", id)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	service := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	since := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	usage, err := service.CollectChannelStatistics(ctx, statisticsTestInputs(server.URL,
		statisticsTestAccount(11), statisticsTestAccount(12)), since, since.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !usage.Channels[1].Complete || usage.Channels[1].UserCharge != 3 || usage.TotalUserCharge != 10 {
		t.Fatalf("retried task did not complete the original collection: %+v", usage)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 || requests["11"] != 1 || requests["12"] != 2 || requests[""] != 1 {
		t.Fatalf("completed accounts or aggregate were reread: %v", requests)
	}
	if len(service.monitorPageSlots) != 0 {
		t.Fatal("retry leaked an HTTP slot")
	}
}

func TestChannelStatisticsRetry429CancellationReleasesSlots(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	transport := &statisticsRetryTransport{base: service.client.Transport, quotaClosed: make(chan struct{})}
	if transport.base == nil {
		transport.base = http.DefaultTransport
	}
	service.client.Transport = transport
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		var page channelStatisticsRemote
		done <- service.getChannelStatisticsPageData(ctx, server.URL+"/api/v1/admin/usage/stats", "fixture-private-key", &page)
	}()
	select {
	case <-transport.quotaClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("fixture did not finish its quota response")
	}
	// Fill every global slot while this task waits on its source cooldown. The
	// quota wait must not keep even one slot, and cancellation must not need one.
	filled := 0
	defer func() {
		for i := 0; i < filled; i++ {
			<-service.monitorPageSlots
		}
	}()
	for filled < monitorPageConcurrency {
		select {
		case service.monitorPageSlots <- struct{}{}:
			filled++
		case <-time.After(time.Second):
			t.Fatal("quota wait held a shared HTTP slot")
		}
	}
	cancel()
	select {
	case err := <-done:
		failure := statisticsAssertSafeError(t, err, server.URL, "fixture-private-key")
		var limited *UpstreamRateLimitError
		if failure.SafeDetails().Category != ChannelStatisticsRateLimited || !errors.As(err, &limited) ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Fatalf("quota cause was replaced while canceling its wait: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceling a quota wait did not stop the original task")
	}
	if requests.Load() != 1 || len(service.monitorPageSlots) != monitorPageConcurrency {
		t.Fatal("canceled wait retried or consumed a caller-owned slot")
	}
}

func TestChannelStatisticsRetry429NeedsOriginalDeadlineBudget(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(map[bool]string{false: "unbounded", true: "insufficient"}[bounded], func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer server.Close()
			service := NewService(nil, nil)
			ctx := context.Background()
			if bounded {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, monitorStationFullFallback)
				defer cancel()
			}
			started := time.Now()
			var page channelStatisticsRemote
			err := service.getChannelStatisticsPageData(ctx, server.URL+"/api/v1/admin/usage/stats", "fixture-private-key", &page)
			failure := statisticsAssertSafeError(t, err, server.URL, "fixture-private-key")
			var limited *UpstreamRateLimitError
			if failure.SafeDetails().Category != ChannelStatisticsRateLimited || !errors.As(err, &limited) ||
				errors.Is(err, context.DeadlineExceeded) || time.Since(started) >= time.Second || requests.Load() != 1 {
				t.Fatalf("retry exceeded the original budget: requests=%d error=%v", requests.Load(), err)
			}
			if len(service.monitorPageSlots) != 0 {
				t.Fatal("insufficient-budget response retained an HTTP slot")
			}
		})
	}
}

func TestChannelStatisticsRetry429AtMostOnce(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var page channelStatisticsRemote
	err := service.getChannelStatisticsPageData(ctx, server.URL+"/api/v1/admin/usage/stats", "fixture-private-key", &page)
	failure := statisticsAssertSafeError(t, err, server.URL, "fixture-private-key")
	if failure.SafeDetails().Category != ChannelStatisticsRateLimited || requests.Load() != 2 || len(service.monitorPageSlots) != 0 {
		t.Fatalf("quota retry was not bounded to one attempt: requests=%d error=%v", requests.Load(), err)
	}
}

func TestChannelStatisticsRetryDoesNotRetryAuthOrInvalidResponse(t *testing.T) {
	for _, fixture := range []struct {
		name     string
		status   int
		body     string
		category ChannelStatisticsErrorCategory
	}{
		{"unauthorized", http.StatusUnauthorized, `{"message":"fixture-private-message"}`, ChannelStatisticsUpstreamError},
		{"forbidden", http.StatusForbidden, `{"message":"fixture-private-message"}`, ChannelStatisticsUpstreamError},
		{"invalid-json", http.StatusOK, `{"code":0,"data":`, ChannelStatisticsInvalidResponse},
		{"missing-amount", http.StatusOK, `{"code":0,"data":{}}`, ChannelStatisticsMissingAmount},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(fixture.status)
				io.WriteString(w, fixture.body)
			}))
			defer server.Close()
			service := NewService(nil, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var page channelStatisticsRemote
			err := service.getChannelStatisticsPageData(ctx, server.URL+"/api/v1/admin/usage/stats", "fixture-private-key", &page)
			failure := statisticsAssertSafeError(t, err, server.URL, "fixture-private-key", "fixture-private-message")
			if failure.SafeDetails().Category != fixture.category || requests.Load() != 1 || len(service.monitorPageSlots) != 0 {
				t.Fatalf("permanent response retried or misclassified: requests=%d details=%+v", requests.Load(), failure.SafeDetails())
			}
		})
	}
}
