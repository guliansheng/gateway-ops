package relay

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestChannelStatisticsGrowingUsageReadsAccountsBeforeAggregate(t *testing.T) {
	const accountCount = 12
	var mu sync.Mutex
	var sampled, accountCharges, aggregateCharges int
	var aggregateCalls atomic.Int64
	var earlyAggregate atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Query().Get("account_id") == "" {
			aggregateCalls.Add(1)
			if sampled != accountCount {
				earlyAggregate.Store(true)
			}
			// Every account continues accumulating usage while its peers are
			// sampled. The last station read observes the latest total.
			aggregateCharges = accountCount * (10 + sampled)
			fmt.Fprintf(w, `{"code":0,"data":{"total_actual_cost":%d}}`, aggregateCharges)
			return
		}
		sampled++
		charge := 10 + sampled
		accountCharges += charge
		fmt.Fprintf(w, `{"code":0,"data":{"total_actual_cost":%d,"total_cost":%d,"total_account_cost":%d}}`, charge, 2*charge, charge)
	}))
	defer server.Close()

	accounts := make([]storage.RelayAccount, accountCount)
	for i := range accounts {
		accounts[i] = statisticsTestAccount(int64(i + 1))
	}
	service := NewService(nil, nil)
	// Include the real per-source pacing budget for all account reads and the
	// final total; the assertion still requires every account to finish first.
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(accountCount+2)*channelStatisticsReadInterval+3*time.Second)
	defer cancel()
	usage, err := service.CollectChannelStatistics(ctx, statisticsTestInputs(server.URL, accounts...), time.Time{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if earlyAggregate.Load() || aggregateCalls.Load() != 1 || sampled != accountCount {
		t.Fatalf("aggregate sampled before account responses: early=%v aggregates=%d accounts=%d", earlyAggregate.Load(), aggregateCalls.Load(), sampled)
	}
	got := usage.Channels[1]
	if !got.Complete || got.MatchedAccountCount != accountCount || got.UserCharge != float64(accountCharges) || got.Cost != float64(accountCharges) || usage.TotalUserCharge != float64(aggregateCharges) {
		t.Fatalf("growing usage lost monetary samples: usage=%+v sampled charges=%d aggregate=%d", usage, accountCharges, aggregateCharges)
	}
	// This difference includes usage accrued between the earlier account
	// responses and the final aggregate; it must not be mislabeled atomic.
	if difference := usage.TotalUserCharge - got.UserCharge; difference <= 0 {
		t.Fatalf("expected positive sampling difference, got %v", difference)
	}
	if len(service.monitorPageSlots) != 0 {
		t.Fatal("collection left an HTTP slot occupied")
	}
}

func TestChannelStatisticsAccountFailureDoesNotFetchAggregate(t *testing.T) {
	var aggregates atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("account_id") == "" {
			aggregates.Add(1)
			fmt.Fprint(w, `{"code":0,"data":{"total_actual_cost":100}}`)
			return
		}
		// A permanent account failure must not proceed to a station total or
		// publish a successful zero-valued channel.
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	service := NewService(nil, nil)
	usage, err := service.CollectChannelStatistics(context.Background(), statisticsTestInputs(server.URL, statisticsTestAccount(11)), time.Time{}, time.Now())
	if err == nil || usage.Channels[1].Complete || aggregates.Load() != 0 || len(service.monitorPageSlots) != 0 {
		t.Fatalf("failed account batch proceeded/published: usage=%+v err=%v aggregates=%d slots=%d", usage, err, aggregates.Load(), len(service.monitorPageSlots))
	}
}
