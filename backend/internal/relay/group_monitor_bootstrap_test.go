package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestMonitorBootstrapSharesTaskAndDoesNotClaimEarlierCutoff(t *testing.T) {
	now := time.Now().UTC()
	started, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Total: 1, Items: []remoteUsage{{ID: 1, GroupID: 1, CreatedAt: now.Add(-time.Second).Format(time.RFC3339Nano)}}}})
	}))
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	service := &Service{client: server.Client()}
	config, _ := monitorWindowConfigFor("90m")
	ids := []int64{1, 2, 3, 4, 5, 6, 7, 8}
	job := service.monitorBootstrapFor(server.URL, "fixture-key", ids, monitorFetchUsage, now, config)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("task did not start")
	}
	for index := 0; index < 10; index++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := service.awaitMonitorBootstrap(ctx, server.URL, "fixture-key", ids, monitorFetchUsage, now, config); err != context.Canceled {
			t.Fatalf("canceled caller: %v", err)
		}
		if shared := service.monitorBootstrapFor(server.URL, "fixture-key", []int64{8, 7, 6, 5, 4, 3, 2, 1}, monitorFetchUsage, now.Add(time.Second), config); shared != job {
			t.Fatal("same task was restarted")
		}
	}
	if len(service.monitorWindows) != 0 {
		t.Fatal("running task stored coverage")
	}
	close(release)
	select {
	case <-job.done:
	case <-time.After(time.Second):
		t.Fatal("task did not finish")
	}
	if job.err != nil || requests.Load() != 1 {
		t.Fatalf("task result: %v calls=%d", job.err, requests.Load())
	}
	if err := service.awaitMonitorBootstrap(context.Background(), server.URL, "fixture-key", ids, monitorFetchUsage, now, config); err != nil {
		t.Fatal(err)
	}
	if err := service.awaitMonitorBootstrap(context.Background(), server.URL, "fixture-key", ids, monitorFetchUsage, now.Add(time.Second), config); err != errMonitorCollecting {
		t.Fatal("older cutoff claimed current coverage")
	}
	for _, id := range ids {
		cached, reusable := service.cachedMonitorWindow(monitorWindowCacheKey(server.URL, "fixture-key", id, monitorFetchUsage, config.key), monitorWindowStart(now, config), now.Add(time.Second))
		if !reusable || !cached.End.Equal(now) || !cached.FullReadAt.Equal(now) {
			t.Fatal("task lost its original cutoff")
		}
	}
}

func TestMonitorBootstrapBoundsActiveTasksAndIsolatesScopes(t *testing.T) {
	now := time.Now().UTC()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	service := &Service{client: server.Client()}
	config, _ := monitorWindowConfigFor("90m")
	ids := []int64{1, 2, 3, 4, 5, 6, 7, 8}
	jobs := []*monitorBootstrap{
		service.monitorBootstrapFor(server.URL, "fixture-key", ids, monitorFetchUsage, now, config),
		service.monitorBootstrapFor(server.URL, "fixture-key", ids, monitorFetchErrors, now, config),
	}
	otherConfig, _ := monitorWindowConfigFor("24h")
	for _, scope := range []struct {
		key    string
		ids    []int64
		config monitorWindowConfig
	}{
		{"other-key", ids, config}, {"fixture-key", []int64{1, 2, 3}, config}, {"fixture-key", ids, otherConfig},
	} {
		if job := service.monitorBootstrapFor(server.URL, scope.key, scope.ids, monitorFetchUsage, now, scope.config); job != nil {
			t.Fatal("scope collision or concurrency cap exceeded")
		}
	}
	close(release)
	for _, job := range jobs {
		select {
		case <-job.done:
		case <-time.After(time.Second):
			t.Fatal("task did not finish")
		}
	}
	service.monitorBootstrapMu.Lock()
	for _, job := range jobs {
		job.finished = time.Now().Add(-monitorBootstrapResultTTL - time.Second)
	}
	service.monitorBootstrapMu.Unlock()
	job := service.monitorBootstrapFor(server.URL, "other-key", ids, monitorFetchUsage, now, config)
	if job == nil || job == jobs[0] {
		t.Fatal("expired task blocked a new scope")
	}
	<-job.done
}

func TestMonitorBootstrapFailedTaskNeverPublishesPartialCoverage(t *testing.T) {
	now := time.Now().UTC()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		// A group-less row cannot be broadcast to every monitored group.
		_, _ = w.Write([]byte(`{"data":{"items":[{"id":1,"created_at":"2026-11-30T00:00:00Z"}],"total":1}}`))
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	config, _ := monitorWindowConfigFor("90m")
	ids := []int64{1, 2, 3, 4, 5, 6, 7, 8}
	job := service.monitorBootstrapFor(server.URL, "fixture-key", ids, monitorFetchUsage, now, config)
	<-job.done
	if job.err == nil || len(service.monitorWindows) != 0 {
		t.Fatal("invalid history was stored as complete")
	}
	if duplicate := service.monitorBootstrapFor(server.URL, "fixture-key", ids, monitorFetchUsage, now, config); duplicate != job || requests.Load() != 1 {
		t.Fatal("failed task was immediately restarted")
	}
}

func TestMonitorBootstrapResultsRevalidatesCapturedCoverage(t *testing.T) {
	now := time.Now().UTC()
	config, _ := monitorWindowConfigFor("90m")
	ids := []int64{1, 2, 3, 4, 5, 6, 7, 8}
	for _, scenario := range []string{"complete", "evicted", "newer", "older", "stale_full_read", "still_collecting"} {
		t.Run(scenario, func(t *testing.T) {
			service := &Service{}
			for _, id := range ids {
				service.storeMonitorWindow(monitorWindowCacheKey("https://fixture.invalid", "fixture-key", id, monitorFetchUsage, config.key), monitorWindowSnapshot{
					Start: monitorWindowStart(now, config), End: now, FullReadAt: now,
					Events: []monitorEvent{{rowID: id, groupID: id, createdAt: now.Add(-time.Minute)}},
				})
			}
			// Simulate a replacement/eviction after the await validation and
			// before the caller captures the snapshots it will actually publish.
			cacheKey := monitorWindowCacheKey("https://fixture.invalid", "fixture-key", 8, monitorFetchUsage, config.key)
			service.monitorWindowMu.Lock()
			last := service.monitorWindows[cacheKey]
			switch scenario {
			case "evicted":
				delete(service.monitorWindows, cacheKey)
			case "newer":
				last.End = now.Add(time.Second)
				service.monitorWindows[cacheKey] = last
			case "older":
				last.End = now.Add(-time.Second)
				service.monitorWindows[cacheKey] = last
			case "stale_full_read":
				last.FullReadAt = now.Add(-monitorWindowFullRefresh)
				service.monitorWindows[cacheKey] = last
			}
			service.monitorWindowMu.Unlock()
			var pending error
			if scenario == "still_collecting" {
				pending = errMonitorCollecting
			}
			results := service.monitorBootstrapResults("https://fixture.invalid", "fixture-key", ids, monitorFetchUsage, now, config, pending)
			if len(results) != len(ids) {
				t.Fatalf("results=%d", len(results))
			}
			for index, result := range results {
				if result.index != index || result.kind != monitorFetchUsage {
					t.Fatalf("result attribution: %+v", result)
				}
				if scenario == "complete" {
					if result.err != nil || len(result.usage) != 1 {
						t.Fatalf("complete snapshot lost: %+v", result)
					}
				} else if result.err != errMonitorCollecting {
					t.Fatalf("partial kind claimed complete: scenario=%s index=%d err=%v", scenario, index, result.err)
				}
			}
			// Published rows are already captured; a subsequent cache eviction
			// must not cause another lookup to replace them with empty coverage.
			service.monitorWindowMu.Lock()
			clear(service.monitorWindows)
			service.monitorWindowMu.Unlock()
			if len(results[0].usage) != 1 || results[0].usage[0].rowID != 1 {
				t.Fatal("published snapshot depended on a later cache read")
			}
		})
	}
}
