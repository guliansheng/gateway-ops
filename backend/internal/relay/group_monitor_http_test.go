package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMonitorPagesRateLimitCoolsSharedSourceWithoutAdvancingCoverage(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("x-api-key") == "limited" {
			w.Header().Set("Retry-After", "17")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"items":[],"total":0}}`))
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	now := time.Now()
	_, err := service.fetchMonitorWindow(context.Background(), server.URL, "limited", 6, monitorFetchUsage, now)
	if monitorCollectionIssue(err) != "rate_limited" || requests.Load() != 1 || len(service.monitorWindows) != 0 {
		t.Fatalf("rate limit: requests=%d cache=%d err=%v", requests.Load(), len(service.monitorWindows), err)
	}
	// Another group/type/range with the same source must not retry the quota.
	config, _ := monitorWindowConfigFor("24h")
	_, err = service.fetchMonitorWindowForConfig(context.Background(), server.URL, "limited", 7, monitorFetchErrors, now, config)
	if monitorCollectionIssue(err) != "rate_limited" || requests.Load() != 1 {
		t.Fatalf("cooldown not shared: requests=%d err=%v", requests.Load(), err)
	}
	until := service.monitorSourceCooldowns[monitorSourceKey(server.URL, "limited")]
	if remaining := time.Until(until); remaining < 16*time.Second || remaining > 17*time.Second {
		t.Fatalf("Retry-After not honored: %s", remaining)
	}
	_, err = service.fetchMonitorWindow(context.Background(), server.URL, "other-credential", 6, monitorFetchUsage, now)
	if err != nil || requests.Load() != 2 {
		t.Fatalf("unrelated credential blocked: requests=%d err=%v", requests.Load(), err)
	}
	service.monitorSourceCooldowns[monitorSourceKey(server.URL, "limited")] = now.Add(-time.Second)
	_, _ = service.fetchMonitorWindow(context.Background(), server.URL, "limited", 6, monitorFetchUsage, now)
	if requests.Load() != 3 {
		t.Fatal("expired cooldown did not permit another request")
	}
}

func TestMonitorPagesResumeSamePageAfterBoundedSourceCooldown(t *testing.T) {
	now := time.Now().UTC()
	var firstPage, secondPage atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		id := int64(1)
		if page == "1" {
			firstPage.Add(1)
		} else {
			id = 2
			if secondPage.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": remoteUsagePage{Items: []remoteUsage{{ID: id, GroupID: 6, CreatedAt: now.Add(-time.Duration(id) * time.Second).Format(time.RFC3339Nano)}}, Total: 2, Pages: 2, PageSize: 1}})
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	started := time.Now()
	events, err := service.fetchMonitorWindow(ctx, server.URL, "fixture-key", 6, monitorFetchUsage, now)
	if err != nil || len(events) != 2 || firstPage.Load() != 1 || secondPage.Load() != 2 || time.Since(started) < time.Second {
		t.Fatalf("quota resume restarted history or skipped cooldown: events=%d first=%d second=%d elapsed=%v err=%v", len(events), firstPage.Load(), secondPage.Load(), time.Since(started), err)
	}
}

func TestMonitorPagesCooldownWaitReleasesSlotsAndHonorsCancellation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		t.Error("canceled cooldown contacted the upstream")
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	service.coolDownMonitorSource(server.URL, "fixture-key", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		var page monitorRemotePage[monitorRemoteUsage]
		finished <- service.getMonitorPage(ctx, server.URL, "fixture-key", &page)
	}()
	// A canceled collector must leave the shared source cooldown in place,
	// release all slots, and never contact the source again.
	cancel()
	select {
	case err := <-finished:
		// Cancellation before reading the quota returns context.Canceled; after
		// entering the cooldown wait, preserve the original 429 so the station
		// cannot restart history as a timeout fallback. Both must stop all work.
		canceled := errors.Is(err, context.Canceled) || monitorCollectionIssue(err) == "rate_limited"
		if !canceled || len(service.monitorPageSlots) != 0 || requests.Load() != 0 || service.monitorSourceCooldownRemaining(server.URL, "fixture-key") <= 0 {
			t.Fatalf("cooldown cancellation leaked work: slots=%d err=%v", len(service.monitorPageSlots), err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled cooldown did not return promptly")
	}
}

func TestMonitorCollectionIssueDoesNotDependOnCompletionOrder(t *testing.T) {
	for _, other := range []string{"timeout", "pagination_limit", "upstream_error"} {
		if mergeMonitorCollectionIssue("rate_limited", other) != "rate_limited" || mergeMonitorCollectionIssue(other, "rate_limited") != "rate_limited" {
			t.Fatalf("quota cause changed with sibling completion: %s", other)
		}
	}
	if mergeMonitorCollectionIssue("rate_limited", "invalid_response") != "invalid_response" || mergeMonitorCollectionIssue("invalid_response", "rate_limited") != "invalid_response" {
		t.Fatal("invalid source data was obscured")
	}
}

func TestMonitorPagesCooldownHeadersAreBounded(t *testing.T) {
	for _, header := range []string{"", "invalid", "0", "9223372036854775807", time.Now().Add(2 * time.Hour).UTC().Format(http.TimeFormat)} {
		service := &Service{}
		service.coolDownMonitorSource("https://fixture.invalid/api/v1/admin/usage", "fixture-key", header)
		until := service.monitorSourceCooldowns[monitorSourceKey("https://fixture.invalid", "fixture-key")]
		if remaining := time.Until(until); remaining < 900*time.Millisecond || remaining > 5*time.Minute {
			t.Fatalf("unbounded Retry-After %q: %s", header, remaining)
		}
	}
}

func TestMonitorPagesMinimalUsageProjectionPreservesCounters(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Hydrated relations are irrelevant to monitoring, even if their schema
		// changes. Scalar fields preserve the same stream/cache interpretation.
		_, _ = w.Write([]byte(`{"code":0,"data":{"items":[{"id":1,"group_id":6,"created_at":"2026-11-30T03:00:00Z","request_id":"fixture","request_type":2,"requested_model":"claude-fixture","first_token_ms":123,"duration_ms":456,"input_tokens":10,"cache_read_tokens":20,"cache_creation_5m_tokens":30,"cache_creation_1h_tokens":40,"account":{"credentials":{"irrelevant":"value"}},"user_email":{"new":"schema"}}],"total":1,"page":1,"pages":1,"page_size":1000}}`))
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	events, err := service.fetchMonitorWindow(context.Background(), server.URL, "fixture-key", 6, monitorFetchUsage, time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC))
	if err != nil || len(events) != 1 {
		t.Fatalf("minimal projection: events=%d err=%v", len(events), err)
	}
	event := events[0]
	if !event.stream || event.model != "claude-fixture" || event.inputTokens != 10 || event.cacheReadTokens != 20 || event.cacheCreationTokens != 70 || event.firstTokenMS == nil || *event.firstTokenMS != 123 {
		t.Fatalf("usage counters changed: %#v", event)
	}
}

func TestMonitorPagesDecoderPreservesResponseLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":{"items":[]}}`, strings.Repeat(" ", maxRemoteJSONResponseBytes))
	}))
	defer server.Close()
	service := &Service{client: server.Client()}
	var page monitorRemotePage[monitorRemoteUsage]
	err := service.getMonitorPage(context.Background(), server.URL, "fixture-key", &page)
	if !errors.Is(err, errRemoteJSONResponseTooLarge) || monitorCollectionIssue(err) != "invalid_response" {
		t.Fatalf("oversized response accepted: %v", err)
	}
}

func BenchmarkMonitorPageDecode(b *testing.B) {
	item := map[string]any{"id": 1, "group_id": 6, "created_at": "2026-11-30T03:00:00Z", "model": "fixture", "stream": true, "input_tokens": 1000, "cache_read_tokens": 9000, "account": map[string]any{"description": strings.Repeat("x", 2500)}}
	items := make([]map[string]any, 1000)
	for index := range items {
		items[index] = item
	}
	payload, _ := json.Marshal(map[string]any{"data": map[string]any{"items": items, "total": 1001, "pages": 2, "page_size": 1000}})
	b.Run("previous_raw_copies", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var envelope remoteEnvelope
			if err := json.Unmarshal(payload, &envelope); err != nil {
				b.Fatal(err)
			}
			var data json.RawMessage
			if err := json.Unmarshal(envelope.Data, &data); err != nil {
				b.Fatal(err)
			}
			var check struct {
				Items json.RawMessage `json:"items"`
			}
			if err := json.Unmarshal(data, &check); err != nil {
				b.Fatal(err)
			}
			var page remoteUsagePage
			if err := json.Unmarshal(data, &page); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("minimal_typed_page", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var page monitorRemotePage[monitorRemoteUsage]
			envelope := struct {
				Data any `json:"data"`
			}{Data: &page}
			if err := json.Unmarshal(payload, &envelope); err != nil {
				b.Fatal(err)
			}
			if !page.monitorPageValid() {
				b.Fatal("missing items")
			}
		}
	})
}
