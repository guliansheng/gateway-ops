package api

import (
	"sync"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Anonymous/rejected traffic must not evict every real management event from the
// bounded writer. Retain the first attempts per source and expose how many were
// suppressed; this limits audit writes only, never authorization decisions.
type accessAuditBudget struct {
	mu      sync.Mutex
	start   time.Time
	clients map[accessAuditBudgetKey]int
	global  [4]int
}

type accessAuditBudgetKey struct {
	ip    string
	class int
}

func (b *accessAuditBudget) allow(record storage.AccessLog, now time.Time) (allowed, priority bool) {
	class, perIP, total := 2, 120, 1200
	switch {
	case record.BlockReason != "":
		class, perIP, total = 0, 60, 600
	case record.Source == "browser" || record.Path == "/api/access-events" || record.Path == "/api/public/access-events":
		class, perIP, total = 1, 60, 600
	case record.Kind == "login_attempt":
		class, perIP, total = 3, 20, 300
	case record.AuthStatus == "authenticated":
		return true, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.start.IsZero() || !now.Before(b.start.Add(time.Minute)) {
		b.start, b.global, b.clients = now, [4]int{}, make(map[accessAuditBudgetKey]int)
	}
	key := accessAuditBudgetKey{ip: record.ClientIP, class: class}
	count, exists := b.clients[key]
	if count >= perIP || b.global[class] >= total || (!exists && len(b.clients) >= 4096) {
		return false, false
	}
	b.clients[key], b.global[class] = count+1, b.global[class]+1
	return true, class == 3
}
