// Package offlineproofpreview is an unconnected, test-only model. All of its
// implementation lives in *_test.go files: it is not a production package,
// handler, scheduler, verifier, storage adapter, or authorization mechanism.
package offlineproofpreview

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"
)

// scope is a synthetic test contract, not an upstream snapshot guarantee.
type scope struct {
	RunID, Station, Operator, Range, UpperBound string
	IdentitySource, IdentityVersion             string
	AuditSource, AuditVersion                   string
	HistorySource, HistoryVersion               string
	OrderVersion                                string
	AsOf, Expires                               time.Time
}

type person struct {
	ID      int64
	Subject string // stable, non-reused identity, only inside the test model
	Email   string // used only to reject ambiguous projections, never as proof
	State   string // active or deleted; deletion semantics are authenticated
}

type historical struct {
	LogID, UserID int64
	TriggeredAt   time.Time
}

type snapshot struct {
	IdentitiesComplete, DeletionSemanticsKnown bool
	HistoryComplete, HistoryConsistent         bool
	AuditStable                                bool
	ObservedAt, Expires                        time.Time
	AuditCommitment                            [32]byte // meaningful only under the injected verifier
	BindingCommitment                          [32]byte // synthetic immutable binding contract
	People                                     []person
	History                                    []historical
	Proof                                      []byte
}

type event struct {
	ID        int64
	Subject   string
	Action    string
	Success   bool
	At        time.Time
	Address   string // deliberately sensitive, not part of the result
	RawDetail string // deliberately sensitive, not part of the result
}

type summary struct {
	ID     int64
	Digest [32]byte
}

type page struct {
	Items []summary
	More  bool
	Next  string
	Proof []byte
}

// The verifier must validate scope, authority, immutable history and audit
// contract, identity lifecycle, and each binding. The model does not turn
// caller-supplied booleans, matching email, or a version string into proof.
// All implementations in this directory are synthetic test fixtures.
type verifier interface {
	verifySnapshot(context.Context, scope, snapshot) error
	verifyPage(context.Context, scope, [32]byte, string, page) error
	verifyDetail(context.Context, scope, summary, event) error
	verifyBinding(context.Context, scope, historical, person, event) (bool, error)
}

type source interface {
	list(context.Context, scope, string) (page, error)
	detail(context.Context, scope, int64) (event, error)
}

type budget struct {
	Pages, Details int
	Duration       time.Duration
}

const (
	maxPagesPerCall   = 10
	maxDetailsPerCall = 200
	maxPageItems      = 200
	maxDuration       = 30 * time.Second
	maxAttempts       = 3
	maxEventsPerRun   = 10000
	maxPagesPerRun    = 1000
	maxIdentities     = 1000
	maxHistoryRows    = 1000
	maxTextBytes      = 4096
	maxCursorBytes    = 256
	maxProofBytes     = 4096
	maxCandidateRefs  = 10000
)

const (
	partial     = "partial"
	complete    = "complete"
	invalidated = "invalidated"
)

// result is the sole externally inspected projection. It intentionally has
// no email, address, subject, proof, cursor, scope, source error or raw body.
type itemResult struct {
	LogID      int64  `json:"log_id"`
	UserID     int64  `json:"user_id"`
	Code       string `json:"code"`
	Source     string `json:"source,omitempty"`
	Reference  int64  `json:"reference_id,omitempty"`
	WouldWrite bool   `json:"would_write"`
}

type result struct {
	Status    string       `json:"status"`
	Reason    string       `json:"reason"`
	Stage     uint64       `json:"stage"`
	Processed int          `json:"processed"`
	Writes    int          `json:"writes"`
	Items     []itemResult `json:"items"`
}

type run struct {
	gate       chan struct{} // waiters respect their own deadline while another advance runs
	callback   chan struct{} // at most one outstanding adapter callback per run
	scope      scope
	snapshot   snapshot
	verifier   verifier
	source     source
	now        func() time.Time
	status     string
	reason     string
	stage      atomic.Uint64
	cursor     string
	visited    map[string]bool
	pageTries  map[string]int
	pending    *page
	index      int
	seen       map[int64][32]byte
	attempts   map[int64]int
	candidates map[int64]map[int64]bool // log ID -> signed audit IDs
	identities map[int64]person
	final      []itemResult
	exhausted  bool
	pageCount  int
	references int
}

func fixedResult(r *run) result {
	out := result{Status: r.status, Reason: r.reason, Stage: r.stage.Load(), Processed: len(r.seen), Writes: 0}
	if r.status == complete {
		out.Items = append([]itemResult(nil), r.final...)
	}
	// Incomplete/invalidated runs emit no history rows or candidate edges.
	// Even a previously successful scope check may have timed out or expired.
	return out
}

func (r *run) stop(reason string) result {
	r.status, r.reason = invalidated, reason
	r.pending = nil
	r.final = nil
	r.candidates = nil
	return fixedResult(r)
}

func scopeValid(s scope, now time.Time) bool {
	for _, field := range []string{s.RunID, s.Station, s.Operator, s.Range, s.UpperBound, s.IdentitySource,
		s.IdentityVersion, s.AuditSource, s.AuditVersion, s.HistorySource, s.HistoryVersion, s.OrderVersion} {
		if field == "" || len(field) > maxTextBytes {
			return false
		}
	}
	return !s.AsOf.IsZero() && !s.AsOf.After(now) && s.Expires.After(now) && s.Expires.After(s.AsOf)
}

// Checks are necessary but never sufficient: the injected verifier must
// authenticate the entire snapshot and its observation-time relationship.
func snapshotValid(s scope, snap snapshot, now time.Time) bool {
	return snap.IdentitiesComplete && snap.DeletionSemanticsKnown && snap.HistoryComplete && snap.HistoryConsistent && snap.AuditStable &&
		!snap.ObservedAt.IsZero() && snap.ObservedAt.Equal(s.AsOf) && snap.Expires.After(now) && !snap.Expires.After(s.Expires)
}

func newRun(s scope, snap snapshot, v verifier, src source, clock func() time.Time) *run {
	r := &run{scope: s, verifier: v, source: src, now: clock, status: partial, reason: "not_checked",
		gate: make(chan struct{}, 1), callback: make(chan struct{}, 1), visited: map[string]bool{"": true}, pageTries: make(map[string]int), seen: make(map[int64][32]byte), attempts: make(map[int64]int),
		candidates: make(map[int64]map[int64]bool), identities: make(map[int64]person)}
	// Refuse oversized snapshots before copying or returning any of their rows.
	if len(snap.People) > maxIdentities || len(snap.History) > maxHistoryRows || len(snap.Proof) > maxProofBytes {
		r.status, r.reason = invalidated, "snapshot_limit"
		return r
	}
	for _, p := range snap.People {
		if len(p.Subject) > maxTextBytes || len(p.Email) > maxTextBytes {
			r.status, r.reason = invalidated, "snapshot_limit"
			return r
		}
	}
	r.snapshot = copySnapshot(snap)
	if v == nil || src == nil || clock == nil {
		r.status, r.reason = invalidated, "proof_unavailable"
		return r
	}
	return r
}

func copySnapshot(snap snapshot) snapshot {
	snap.People = append([]person(nil), snap.People...)
	snap.History = append([]historical(nil), snap.History...)
	snap.Proof = append([]byte(nil), snap.Proof...)
	return snap
}

// bounded returns by the deadline even if a synthetic callback ignores its
// context. The per-run slot prevents retries from accumulating goroutines or
// overlapping calls to an adapter. Go cannot kill a stuck callback: its slot
// stays occupied until it returns. This does not isolate side-effectful code.
func bounded[T any](ctx context.Context, slot chan struct{}, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-slot
		return zero, err
	}
	type answer struct {
		value T
		err   error
	}
	ch := make(chan answer, 1)
	go func() {
		defer func() { <-slot }()
		v, err := fn(ctx)
		ch <- answer{v, err}
	}()
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case a := <-ch:
		return a.value, a.err
	}
}

func interrupted(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	return "cancelled"
}

func (r *run) partial(reason string) result {
	r.status, r.reason = partial, reason
	return fixedResult(r)
}

func (r *run) validateSnapshot(ctx context.Context) string {
	if !scopeValid(r.scope, r.now()) || !snapshotValid(r.scope, r.snapshot, r.now()) {
		return "snapshot_unproven"
	}
	s, snap, v := r.scope, copySnapshot(r.snapshot), r.verifier
	_, err := bounded(ctx, r.callback, func(c context.Context) (struct{}, error) {
		return struct{}{}, v.verifySnapshot(c, s, snap)
	})
	if ctx.Err() != nil {
		return interrupted(ctx)
	}
	if err != nil {
		return "snapshot_rejected"
	}
	// A verifier may complete just as the scope expires.
	if !scopeValid(r.scope, r.now()) || !snapshotValid(r.scope, r.snapshot, r.now()) {
		return "snapshot_unproven"
	}
	return ""
}

func (r *run) validateIdentities() bool {
	ids := make(map[int64]bool)
	subjects := make(map[string]bool)
	emails := make(map[string]bool)
	identities := make(map[int64]person)
	for _, p := range r.snapshot.People {
		email := strings.ToLower(strings.TrimSpace(p.Email))
		if p.ID <= 0 || p.Subject == "" || (p.State != "active" && p.State != "deleted") || ids[p.ID] || subjects[p.Subject] || (email != "" && emails[email]) {
			return false
		}
		ids[p.ID], subjects[p.Subject] = true, true
		if email != "" {
			emails[email] = true
		}
		identities[p.ID] = p
	}
	logs := make(map[int64]bool)
	for _, h := range r.snapshot.History {
		if h.LogID <= 0 || h.UserID <= 0 || h.TriggeredAt.IsZero() || h.TriggeredAt.After(r.scope.AsOf) || logs[h.LogID] {
			return false
		}
		logs[h.LogID] = true
	}
	r.identities = identities
	return true
}

func digest(e event) [32]byte {
	b, _ := json.Marshal(e)
	return sha256.Sum256(b)
}

// advance performs only in-memory fixture operations; it has no network or
// storage integration. Calls are serialized to make page/cursor state atomic.
func (r *run) advance(parent context.Context, supplied scope, b budget) result {
	// Scope is immutable after run creation, so reject mismatches before budget
	// validation or gate waits can disclose progress through their responses.
	if supplied != r.scope {
		return result{Status: invalidated, Reason: "scope_changed"}
	}
	// Include serialization wait in the caller's deadline. A waiting request
	// must not see another operator's results or mutate the in-progress state.
	if parent == nil || b.Pages < 1 || b.Pages > maxPagesPerCall || b.Details < 1 || b.Details > maxDetailsPerCall || b.Duration <= 0 || b.Duration > maxDuration {
		return result{Status: partial, Reason: "invalid_budget", Stage: r.stage.Load()}
	}
	ctx, cancel := context.WithTimeout(parent, b.Duration)
	defer cancel()
	select {
	case <-ctx.Done():
		return result{Status: partial, Reason: interrupted(ctx), Stage: r.stage.Load()}
	case r.gate <- struct{}{}:
	}
	defer func() { <-r.gate }()
	if r.status == invalidated {
		return fixedResult(r)
	}
	if ctx.Err() != nil {
		return r.partial(interrupted(ctx))
	}
	if why := r.validateSnapshot(ctx); why != "" {
		if why == "timeout" || why == "cancelled" {
			return r.partial(why)
		}
		return r.stop(why)
	}
	if !r.validateIdentities() {
		return r.stop("identity_ambiguous")
	}
	if r.exhausted {
		return r.finish()
	}
	pages, details := 0, 0
	for {
		if ctx.Err() != nil {
			return r.partial(interrupted(ctx))
		}
		if r.pending == nil {
			if pages == b.Pages {
				return r.partial("page_budget")
			}
			if r.pageCount >= maxPagesPerRun {
				return r.stop("run_limit")
			}
			if r.pageTries[r.cursor] >= maxAttempts {
				return r.partial("retry_exhausted")
			}
			scopeValue, cursor, src := r.scope, r.cursor, r.source
			r.pageTries[cursor]++
			pg, err := bounded(ctx, r.callback, func(c context.Context) (page, error) { return src.list(c, scopeValue, cursor) })
			pages++
			if ctx.Err() != nil {
				return r.partial(interrupted(ctx))
			}
			if err != nil {
				return r.partial("page_unavailable")
			}
			if len(pg.Items) > maxPageItems || len(pg.Proof) > maxProofBytes || len(pg.Next) > maxCursorBytes ||
				(pg.More && (pg.Next == "" || r.visited[pg.Next] || len(pg.Items) == 0)) || (!pg.More && pg.Next != "") {
				return r.stop("page_invalid")
			}
			// Isolate both state and the verifier's possibly late callback.
			pg.Items = append([]summary(nil), pg.Items...)
			pg.Proof = append([]byte(nil), pg.Proof...)
			checked := pg
			checked.Items = append([]summary(nil), pg.Items...)
			checked.Proof = append([]byte(nil), pg.Proof...)
			v, commitment := r.verifier, r.snapshot.AuditCommitment
			_, err = bounded(ctx, r.callback, func(c context.Context) (struct{}, error) {
				return struct{}{}, v.verifyPage(c, scopeValue, commitment, cursor, checked)
			})
			if ctx.Err() != nil {
				return r.partial(interrupted(ctx))
			}
			if err != nil {
				return r.stop("page_invalid")
			}
			r.pageCount++
			r.pending, r.index = &pg, 0
		}
		for r.index < len(r.pending.Items) {
			s := r.pending.Items[r.index]
			if s.ID <= 0 {
				return r.stop("event_invalid")
			}
			if previous, ok := r.seen[s.ID]; ok {
				if previous != s.Digest {
					return r.stop("event_conflict")
				}
				r.index++
				continue
			}
			if len(r.seen) >= maxEventsPerRun {
				return r.stop("run_limit")
			}
			if details == b.Details {
				return r.partial("detail_budget")
			}
			if r.attempts[s.ID] >= maxAttempts {
				return r.partial("retry_exhausted")
			}
			scopeValue, src := r.scope, r.source
			// Charge every detail attempt, including timeouts or later verifier
			// interruptions, before calling a potentially slow fixture.
			r.attempts[s.ID]++
			e, err := bounded(ctx, r.callback, func(c context.Context) (event, error) { return src.detail(c, scopeValue, s.ID) })
			details++
			if ctx.Err() != nil {
				return r.partial(interrupted(ctx))
			}
			if err != nil {
				return r.partial("detail_unavailable")
			}
			if len(e.Subject) > maxTextBytes || len(e.Action) > maxTextBytes || len(e.Address) > maxTextBytes || len(e.RawDetail) > maxTextBytes {
				return r.stop("detail_invalid")
			}
			v := r.verifier
			_, err = bounded(ctx, r.callback, func(c context.Context) (struct{}, error) {
				return struct{}{}, v.verifyDetail(c, scopeValue, s, e)
			})
			if ctx.Err() != nil {
				return r.partial(interrupted(ctx))
			}
			_, ipErr := netip.ParseAddr(e.Address)
			if err != nil || e.ID != s.ID || digest(e) != s.Digest || e.Subject == "" || e.At.IsZero() || e.At.After(r.scope.AsOf) || e.Action != "registration" || !e.Success || ipErr != nil {
				return r.stop("detail_invalid")
			}
			// Candidate updates are staged so an interrupted binding check never
			// marks the event processed or leaves half of its candidates committed.
			matched := make([]int64, 0)
			for _, h := range r.snapshot.History {
				p, found := r.identities[h.UserID]
				if !found || p.State != "active" || p.Subject != e.Subject || e.At.After(h.TriggeredAt) {
					continue
				}
				ok, err := bounded(ctx, r.callback, func(c context.Context) (bool, error) {
					return v.verifyBinding(c, scopeValue, h, p, e)
				})
				if ctx.Err() != nil {
					return r.partial(interrupted(ctx))
				}
				if err != nil {
					return r.stop("binding_rejected")
				}
				if !ok {
					// A verifier's negative result does not prove that this
					// potential registration is irrelevant. In particular,
					// another confirmed candidate must not hide missing proof.
					return r.partial("identity_unproven")
				}
				matched = append(matched, h.LogID)
			}
			if r.references+len(matched) > maxCandidateRefs {
				return r.stop("run_limit")
			}
			for _, id := range matched {
				if r.candidates[id] == nil {
					r.candidates[id] = make(map[int64]bool)
				}
				r.candidates[id][s.ID] = true
			}
			r.references += len(matched)
			r.seen[s.ID] = s.Digest
			r.index++
			r.stage.Add(1)
		}
		more, next := r.pending.More, r.pending.Next
		r.pending, r.index = nil, 0
		r.stage.Add(1)
		if more {
			r.visited[next] = true
			r.cursor = next
			continue
		}
		r.exhausted = true
		if why := r.validateSnapshot(ctx); why != "" {
			if why == "timeout" || why == "cancelled" {
				return r.partial(why)
			}
			return r.stop(why)
		}
		return r.finish()
	}
}

func (r *run) finish() result {
	items := make([]itemResult, 0, len(r.snapshot.History))
	for _, h := range r.snapshot.History {
		item := itemResult{LogID: h.LogID, UserID: h.UserID, Code: "identity_unproven"}
		p, found := r.identities[h.UserID]
		if !found || p.State == "deleted" {
			item.Code = "no_current_user"
		} else if len(r.candidates[h.LogID]) == 1 {
			for id := range r.candidates[h.LogID] {
				item.Code, item.Source, item.Reference = "confirmed", "registration_audit", id
			}
		} else if len(r.candidates[h.LogID]) > 1 {
			return r.stop("identity_conflict")
		}
		items = append(items, item)
	}
	// Do not promote a run with an unproven identity into complete, nor leak
	// otherwise confirmed candidate edges alongside a partial source.
	for _, item := range items {
		if item.Code == "identity_unproven" {
			return r.partial("identity_unproven")
		}
	}
	r.final, r.status, r.reason = items, complete, "complete"
	return fixedResult(r)
}
