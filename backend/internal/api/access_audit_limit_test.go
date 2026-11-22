package api

import (
	"fmt"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestAccessAuditBudgetsAreBoundedPerSourceAndClass(t *testing.T) {
	now := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		record   storage.AccessLog
		limit    int
		priority bool
	}{
		{"blocked", storage.AccessLog{BlockReason: "ip_blocklist"}, 60, false},
		{"browser", storage.AccessLog{Source: "browser"}, 60, false},
		{"rejected telemetry", storage.AccessLog{Path: "/api/access-events", StatusCode: 429}, 60, false},
		{"public telemetry", storage.AccessLog{Path: "/api/public/access-events", StatusCode: 400}, 60, false},
		{"anonymous HTTP", storage.AccessLog{Path: "/api/private", AuthStatus: "anonymous"}, 120, false},
		{"login", storage.AccessLog{Kind: "login_attempt", AuthStatus: "anonymous"}, 20, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var budget accessAuditBudget
			tc.record.ClientIP = "198.51.100.1"
			for i := 0; i < tc.limit+100; i++ {
				allowed, priority := budget.allow(tc.record, now)
				if allowed != (i < tc.limit) || (allowed && priority != tc.priority) {
					t.Fatalf("request %d allowed=%v priority=%v", i+1, allowed, priority)
				}
			}
			if allowed, _ := budget.allow(tc.record, now.Add(time.Minute)); !allowed {
				t.Fatal("budget did not reset after one minute")
			}
		})
	}
}

func TestAccessAuditGlobalBudgetPreservesIndependentLoginCapacity(t *testing.T) {
	var budget accessAuditBudget
	now := time.Now()
	for i := 0; i < 10000; i++ {
		allowed, _ := budget.allow(storage.AccessLog{ClientIP: fmt.Sprintf("192.0.%d.%d", i/256, i%256), Source: "browser"}, now)
		if allowed != (i < 600) {
			t.Fatalf("global browser budget at %d: allowed=%v", i, allowed)
		}
	}
	if len(budget.clients) != 600 {
		t.Fatalf("over-budget clients allocated unbounded state: %d", len(budget.clients))
	}
	for _, record := range []storage.AccessLog{
		{ClientIP: "192.0.2.1", Kind: "login_attempt"},
		{ClientIP: "192.0.2.1", BlockReason: "ip_blocklist"},
		{ClientIP: "192.0.2.1", AuthStatus: "authenticated"},
	} {
		if allowed, _ := budget.allow(record, now); !allowed {
			t.Fatalf("browser flood consumed another class's budget: %+v", record)
		}
	}
}

func TestAccessAuditWriterReservesQueueForLoginAndAuthenticatedHTTP(t *testing.T) {
	// No worker: deterministic queue occupancy models a stalled database.
	writer := &accessLogWriter{queue: make(chan storage.AccessLog, 4096)}
	for i := 0; i < cap(writer.queue)-512; i++ {
		writer.queue <- storage.AccessLog{}
	}
	writer.enqueue(storage.AccessLog{ClientIP: "192.0.2.1", Source: "browser"})
	writer.enqueue(storage.AccessLog{ClientIP: "192.0.2.1", BlockReason: "ip_blocklist"})
	if len(writer.queue) != 3584 || writer.stats().Suppressed != 2 {
		t.Fatalf("anonymous traffic used reserved capacity: %+v", writer.stats())
	}
	writer.enqueue(storage.AccessLog{ClientIP: "192.0.2.1", Kind: "login_attempt"})
	writer.enqueue(storage.AccessLog{ClientIP: "192.0.2.1", AuthStatus: "authenticated"})
	if len(writer.queue) != 3586 || writer.stats().Dropped != 0 {
		t.Fatalf("priority event could not use reserve: %+v", writer.stats())
	}
	writer.closed.Store(true)
	writer.enqueue(storage.AccessLog{AuthStatus: "authenticated"})
	if writer.stats().Dropped != 1 {
		t.Fatal("post-shutdown attempt was not counted as dropped")
	}
}
