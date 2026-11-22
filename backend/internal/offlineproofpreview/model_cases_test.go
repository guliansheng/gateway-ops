package offlineproofpreview

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// Only a synthetic fixture knows this key. HMAC makes the tests meaningful:
// setting a Boolean or changing a version/page does not itself supply proof.
// This is NOT a real verifier, production credential, or upstream contract.
var fixtureKey = []byte("synthetic-fixture-key-not-a-real-credential")

func signFixture(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	mac := hmac.New(sha256.New, fixtureKey)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

func snapshotSignature(s scope, snap snapshot) []byte {
	snap.Proof = nil
	return signFixture(struct {
		Scope    scope
		Snapshot snapshot
	}{s, snap})
}

func pageSignature(s scope, commitment [32]byte, cursor string, p page) []byte {
	p.Proof = nil
	return signFixture(struct {
		Scope      scope
		Commitment [32]byte
		Cursor     string
		Page       page
	}{s, commitment, cursor, p})
}

func fixturePageDigest(p page) [32]byte {
	p.Proof = nil
	b, err := json.Marshal(p)
	if err != nil {
		panic(err)
	}
	return sha256.Sum256(b)
}

type bindingKey struct{ logID, userID, eventID int64 }

type fixture struct {
	scope       scope
	snap        snapshot
	events      map[int64]event
	pages       map[string]page
	manifest    map[string][32]byte // fixture-owned immutable manifest, not a real proof
	bindings    map[bindingKey]bool
	detailCalls map[int64]int
	listCalls   int
	failDetail  map[int64]int
	failPage    bool
	revoked     bool
	wait        bool
}

func newFixture(n int) *fixture {
	asOf := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := scope{RunID: "synthetic-run", Station: "fixture-station", Operator: "fixture-operator", Range: "fixture-range", UpperBound: "fixture-upper-bound", IdentitySource: "fixture-identity", IdentityVersion: "i1", AuditSource: "fixture-audit", AuditVersion: "a1", HistorySource: "fixture-history", HistoryVersion: "h1", OrderVersion: "ascending-v1", AsOf: asOf, Expires: asOf.Add(time.Hour)}
	f := &fixture{scope: s, events: make(map[int64]event), pages: make(map[string]page), bindings: make(map[bindingKey]bool), detailCalls: make(map[int64]int), failDetail: make(map[int64]int)}
	f.snap = snapshot{IdentitiesComplete: true, DeletionSemanticsKnown: true, HistoryComplete: true, HistoryConsistent: true, AuditStable: true, ObservedAt: asOf, Expires: s.Expires, People: []person{{ID: 7, Subject: "fixture-stable-subject", Email: "fixture@example.invalid", State: "active"}}, History: []historical{{LogID: 11, UserID: 7, TriggeredAt: asOf.Add(-time.Minute)}}}
	for i := 1; i <= n; i++ {
		id := int64(i)
		subject := fmt.Sprintf("other-subject-%d", i)
		if i == n {
			subject = "fixture-stable-subject"
			f.bindings[bindingKey{11, 7, id}] = true
		}
		f.events[id] = event{ID: id, Subject: subject, Action: "registration", Success: true, At: asOf.Add(-time.Hour), Address: "203.0.113.42", RawDetail: "secret-raw-fixture-marker"}
	}
	f.rebuildPages(n)
	return f
}

func (f *fixture) rebuildPages(n int) {
	f.pages = make(map[string]page)
	if n == 0 {
		f.pages[""] = page{}
		f.sealPages()
		return
	}
	for start := 0; start < n; start += 200 {
		cursor := ""
		if start > 0 {
			cursor = fmt.Sprintf("fixture-cursor-%d", start)
		}
		end := start + 200
		if end > n {
			end = n
		}
		p := page{More: end < n}
		if p.More {
			p.Next = fmt.Sprintf("fixture-cursor-%d", end)
		}
		for i := start + 1; i <= end; i++ {
			e := f.events[int64(i)]
			p.Items = append(p.Items, summary{ID: e.ID, Digest: digest(e)})
		}
		f.pages[cursor] = p
	}
	f.sealPages()
}

// sealPages simulates a trusted fixture producing one immutable manifest and
// signatures, before the run starts. It is NOT a real upstream snapshot API.
func (f *fixture) sealPages() {
	f.manifest = make(map[string][32]byte, len(f.pages))
	for cursor, p := range f.pages {
		f.manifest[cursor] = fixturePageDigest(p)
	}
	encoded, err := json.Marshal(f.manifest)
	if err != nil {
		panic(err)
	}
	f.snap.AuditCommitment = sha256.Sum256(encoded)
	f.snap.BindingCommitment = f.bindingCommitment()
	for cursor, p := range f.pages {
		p.Proof = pageSignature(f.scope, f.snap.AuditCommitment, cursor, p)
		f.pages[cursor] = p
	}
	f.snap.Proof = snapshotSignature(f.scope, f.snap)
}

// bindingCommitment represents the synthetic authority's immutable binding
// contract. A real provider must independently prove revocation and lifecycle;
// this in-memory digest is deliberately not a production attestation.
func (f *fixture) bindingCommitment() [32]byte {
	type bindingEntry struct {
		LogID, UserID, EventID int64
		Allowed                bool
	}
	entries := make([]bindingEntry, 0, len(f.bindings))
	for k, allowed := range f.bindings {
		entries = append(entries, bindingEntry{k.logID, k.userID, k.eventID, allowed})
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.LogID != b.LogID {
			return a.LogID < b.LogID
		}
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		return a.EventID < b.EventID
	})
	data, err := json.Marshal(entries)
	if err != nil {
		panic(err)
	}
	return sha256.Sum256(data)
}

func (f *fixture) verifySnapshot(_ context.Context, s scope, snap snapshot) error {
	if f.revoked || s != f.scope || f.bindingCommitment() != snap.BindingCommitment || !hmac.Equal(snap.Proof, f.snap.Proof) || !hmac.Equal(snapshotSignature(s, snap), snap.Proof) {
		return errors.New("private-verifier-marker")
	}
	return nil
}

func (f *fixture) verifyPage(_ context.Context, s scope, commitment [32]byte, cursor string, p page) error {
	expected, ok := f.manifest[cursor]
	encoded, err := json.Marshal(f.manifest)
	if err != nil || f.revoked || s != f.scope || commitment != f.snap.AuditCommitment || sha256.Sum256(encoded) != commitment ||
		!ok || expected != fixturePageDigest(p) || !hmac.Equal(pageSignature(s, commitment, cursor, p), p.Proof) {
		return errors.New("private-page-marker")
	}
	return nil
}

func (f *fixture) verifyDetail(_ context.Context, s scope, sum summary, e event) error {
	original, ok := f.events[sum.ID]
	if f.revoked || s != f.scope || !ok || digest(original) != sum.Digest || digest(e) != sum.Digest {
		return errors.New("private-detail-marker")
	}
	return nil
}

func (f *fixture) verifyBinding(_ context.Context, _ scope, h historical, p person, e event) (bool, error) {
	if f.revoked {
		return false, errors.New("private-binding-marker")
	}
	return f.bindings[bindingKey{h.LogID, p.ID, e.ID}], nil
}

func (f *fixture) list(ctx context.Context, _ scope, cursor string) (page, error) {
	f.listCalls++
	if f.wait {
		<-ctx.Done()
		return page{}, ctx.Err()
	}
	if f.failPage {
		return page{}, errors.New("private-page-marker")
	}
	p, ok := f.pages[cursor]
	if !ok {
		return page{}, errors.New("private-page-marker")
	}
	return p, nil
}

func (f *fixture) detail(_ context.Context, _ scope, id int64) (event, error) {
	f.detailCalls[id]++
	if f.failDetail[id] > 0 {
		f.failDetail[id]--
		return event{}, errors.New("private-detail-marker")
	}
	e, ok := f.events[id]
	if !ok {
		return event{}, errors.New("private-detail-marker")
	}
	return e, nil
}

func (f *fixture) runner() *run {
	return newRun(f.scope, f.snap, f, f, func() time.Time { return f.scope.AsOf.Add(time.Minute) })
}

func standardBudget() budget { return budget{Pages: 10, Details: 200, Duration: 5 * time.Second} }

func scan(t *testing.T, r *run, s scope, b budget) (result, int) {
	t.Helper()
	for i := 1; i <= 5000; i++ {
		out := r.advance(context.Background(), s, b)
		if out.Status != partial {
			return out, i
		}
		if out.Reason != "page_budget" && out.Reason != "detail_budget" {
			t.Fatalf("unexpected partial: %+v", out)
		}
	}
	t.Fatal("fixture failed to terminate")
	return result{}, 0
}

func TestOfflineSyntheticMoreThan1000ResumeAndBaseline(t *testing.T) {
	const n = 1203
	f := newFixture(n)
	r := f.runner()
	out, calls := scan(t, r, f.scope, standardBudget())
	if out.Status != complete || out.Processed != n || calls < 7 || len(out.Items) != 1 || out.Items[0].Code != "confirmed" || out.Items[0].Reference != n || out.Writes != 0 {
		t.Fatalf("unexpected resumed result: calls=%d result=%+v", calls, out)
	}
	for id := int64(1); id <= n; id++ {
		if f.detailCalls[id] != 1 {
			t.Fatalf("detail %d calls=%d", id, f.detailCalls[id])
		}
	}
	f2 := newFixture(n)
	b := standardBudget()
	b.Pages, b.Details = 1, 37
	out2, calls2 := scan(t, f2.runner(), f2.scope, b)
	if calls2 <= calls || !reflect.DeepEqual(out, out2) {
		t.Fatalf("different budgets changed result: calls=%d/%d", calls, calls2)
	}
	before := f.listCalls
	if again := r.advance(context.Background(), f.scope, standardBudget()); !reflect.DeepEqual(again, out) || before != f.listCalls {
		t.Fatal("completed retry reread or changed result")
	}
}

func TestOfflinePartialNeverLeaksCandidates(t *testing.T) {
	f := newFixture(201)
	// Let the first page contain a verified candidate, but do not finish scan.
	first := f.events[1]
	first.Subject = f.snap.People[0].Subject
	f.events[1] = first
	f.bindings[bindingKey{11, 7, 1}] = true
	f.rebuildPages(201)
	b := standardBudget()
	b.Details = 1
	out := f.runner().advance(context.Background(), f.scope, b)
	if out.Status != partial || out.Reason != "detail_budget" || len(out.Items) != 0 {
		t.Fatalf("partial leaked candidate: %+v", out)
	}
}

func TestOfflinePageRetriesAreBounded(t *testing.T) {
	f := newFixture(1)
	f.failPage = true
	r := f.runner()
	for i := 0; i < maxAttempts; i++ {
		out := r.advance(context.Background(), f.scope, standardBudget())
		if out.Status != partial || out.Reason != "page_unavailable" || out.Processed != 0 {
			t.Fatalf("page attempt %d: %+v", i+1, out)
		}
	}
	calls := f.listCalls
	out := r.advance(context.Background(), f.scope, standardBudget())
	if out.Status != partial || out.Reason != "retry_exhausted" || f.listCalls != calls {
		t.Fatalf("page retries not bounded: %+v calls=%d/%d", out, calls, f.listCalls)
	}
}

func TestOfflineRetryDedupAndConflicts(t *testing.T) {
	t.Run("retry succeeds without double counting", func(t *testing.T) {
		f := newFixture(2)
		f.failDetail[2] = 1
		r := f.runner()
		if x := r.advance(context.Background(), f.scope, standardBudget()); x.Status != partial || x.Reason != "detail_unavailable" || x.Processed != 1 {
			t.Fatalf("unexpected first attempt: %+v", x)
		}
		if x := r.advance(context.Background(), f.scope, standardBudget()); x.Status != complete || x.Processed != 2 || f.detailCalls[1] != 1 || f.detailCalls[2] != 2 {
			t.Fatalf("unexpected retry: %+v", x)
		}
	})
	t.Run("retry limit", func(t *testing.T) {
		f := newFixture(1)
		f.failDetail[1] = 9
		r := f.runner()
		for i := 0; i < maxAttempts; i++ {
			if out := r.advance(context.Background(), f.scope, standardBudget()); out.Reason != "detail_unavailable" {
				t.Fatalf("attempt %d: %+v", i, out)
			}
		}
		if out := r.advance(context.Background(), f.scope, standardBudget()); out.Reason != "retry_exhausted" || f.detailCalls[1] != maxAttempts {
			t.Fatalf("retry limit: %+v", out)
		}
	})
	for _, tc := range []struct {
		name     string
		conflict bool
		want     string
	}{{"same event duplicate", false, complete}, {"same ID different digest", true, invalidated}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(1)
			p := f.pages[""]
			again := p.Items[0]
			if tc.conflict {
				again.Digest[0] ^= 0xff
			}
			p.Items = append(p.Items, again)
			f.pages[""] = p
			f.sealPages() // an authenticated fixture can still contain duplicate IDs
			out := f.runner().advance(context.Background(), f.scope, standardBudget())
			if out.Status != tc.want || f.detailCalls[1] != 1 || (tc.conflict && out.Reason != "event_conflict") {
				t.Fatalf("duplicate result: %+v calls=%d", out, f.detailCalls[1])
			}
		})
	}
}

func TestOfflineWrongScopeDoesNotLeakProgressBeforeBudgetOrGate(t *testing.T) {
	f := newFixture(201)
	r := f.runner()
	b := standardBudget()
	b.Details = 1
	first := r.advance(context.Background(), f.scope, b)
	if first.Status != partial || first.Stage == 0 || first.Processed != 1 {
		t.Fatalf("expected progressed partial run: %+v", first)
	}

	wrong := f.scope
	wrong.Operator += "-other"
	invalid := standardBudget()
	invalid.Details = 0
	denied := r.advance(context.Background(), wrong, invalid)
	if denied.Status != invalidated || denied.Reason != "scope_changed" || denied.Stage != 0 || denied.Processed != 0 || len(denied.Items) != 0 {
		t.Fatalf("invalid-budget response disclosed progress: %+v", denied)
	}

	// Hold the run gate to exercise the path that would otherwise time out
	// while waiting. A wrong scope must be rejected without waiting or exposing
	// the current stage, and the owner must still be able to resume afterward.
	r.gate <- struct{}{}
	short := standardBudget()
	short.Duration = 20 * time.Millisecond
	denied = r.advance(context.Background(), wrong, short)
	<-r.gate
	if denied.Status != invalidated || denied.Reason != "scope_changed" || denied.Stage != 0 || denied.Processed != 0 || len(denied.Items) != 0 {
		t.Fatalf("gate-held wrong-scope response leaked or waited: %+v", denied)
	}

	resumed, _ := scan(t, r, f.scope, standardBudget())
	if resumed.Status != complete || resumed.Processed != 201 || len(resumed.Items) != 1 {
		t.Fatalf("owner could not resume after rejected calls: %+v", resumed)
	}
}

func TestOfflineWrongScopeCannotDestroyPartialRun(t *testing.T) {
	f := newFixture(201)
	r := f.runner()
	b := standardBudget()
	b.Details = 1
	first := r.advance(context.Background(), f.scope, b)
	if first.Status != partial || first.Processed != 1 {
		t.Fatalf("expected resumable partial run: %+v", first)
	}
	for _, mutate := range []func(*scope){
		func(s *scope) { s.Operator += "-other" },
		func(s *scope) { s.Station += "-other" },
	} {
		wrong := f.scope
		mutate(&wrong)
		denied := r.advance(context.Background(), wrong, standardBudget())
		if denied.Status != invalidated || denied.Reason != "scope_changed" || len(denied.Items) != 0 || denied.Stage != 0 {
			t.Fatalf("wrong scope response: first=%+v denied=%+v", first, denied)
		}
	}
	resumed, calls := scan(t, r, f.scope, standardBudget())
	if resumed.Status != complete || resumed.Processed != 201 || len(resumed.Items) != 1 || calls < 1 || f.listCalls != 2 {
		t.Fatalf("authorized resume after wrong-scope calls failed: advance_calls=%d list_calls=%d result=%+v", calls, f.listCalls, resumed)
	}
	for id := int64(1); id <= 201; id++ {
		if f.detailCalls[id] != 1 {
			t.Fatalf("wrong-scope request changed detail state: id=%d calls=%d", id, f.detailCalls[id])
		}
	}
}

func TestOfflineScopeExpiryAuthorizationAndProof(t *testing.T) {
	for _, mutate := range []struct {
		name string
		fn   func(*scope)
	}{
		{"wrong operator does not destroy run", func(s *scope) { s.Operator += "-other" }},
		{"wrong station does not destroy run", func(s *scope) { s.Station += "-other" }},

		{"run", func(s *scope) { s.RunID += "x" }}, {"station", func(s *scope) { s.Station += "x" }},
		{"operator", func(s *scope) { s.Operator += "x" }}, {"range", func(s *scope) { s.Range += "x" }},
		{"upper bound", func(s *scope) { s.UpperBound += "x" }}, {"identity version", func(s *scope) { s.IdentityVersion += "x" }},
		{"audit version", func(s *scope) { s.AuditVersion += "x" }}, {"history version", func(s *scope) { s.HistoryVersion += "x" }},
		{"source", func(s *scope) { s.AuditSource += "x" }}, {"order", func(s *scope) { s.OrderVersion += "x" }},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			f := newFixture(1)
			r := f.runner()
			s := f.scope
			mutate.fn(&s)
			out := r.advance(context.Background(), s, standardBudget())
			if out.Status != invalidated || out.Reason != "scope_changed" || len(out.Items) != 0 || f.listCalls != 0 {
				t.Fatalf("scope mutation accepted or disclosed records: %+v", out)
			}
			resumed := r.advance(context.Background(), f.scope, standardBudget())
			if resumed.Status != complete || resumed.Processed != 1 || len(resumed.Items) != 1 || f.listCalls != 1 {
				t.Fatalf("mismatched request invalidated legitimate run: %+v", resumed)
			}
		})
	}
	t.Run("scope signed for another version", func(t *testing.T) {
		f := newFixture(1)
		f.scope.AuditVersion = "self-reported"
		out := f.runner().advance(context.Background(), f.scope, standardBudget())
		if out.Status != invalidated || out.Reason != "snapshot_rejected" || f.listCalls != 0 {
			t.Fatalf("version alone became proof: %+v", out)
		}
	})
	t.Run("revocation on resume", func(t *testing.T) {
		f := newFixture(201)
		r := f.runner()
		b := standardBudget()
		b.Details = 1
		if out := r.advance(context.Background(), f.scope, b); out.Status != partial {
			t.Fatal("expected partial")
		}
		f.revoked = true
		out := r.advance(context.Background(), f.scope, b)
		if out.Status != invalidated || out.Reason != "snapshot_rejected" || len(out.Items) != 0 {
			t.Fatalf("revoked authority accepted: %+v", out)
		}
	})
	t.Run("expired on resume", func(t *testing.T) {
		f := newFixture(201)
		now := f.scope.AsOf.Add(time.Minute)
		r := newRun(f.scope, f.snap, f, f, func() time.Time { return now })
		b := standardBudget()
		b.Details = 1
		_ = r.advance(context.Background(), f.scope, b)
		now = f.scope.Expires
		if out := r.advance(context.Background(), f.scope, b); out.Status != invalidated || out.Reason != "snapshot_unproven" {
			t.Fatalf("expired snapshot accepted: %+v", out)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(*snapshot)
	}{
		{"no proof", func(s *snapshot) { s.Proof = nil }},
		{"self asserted complete", func(s *snapshot) { s.IdentitiesComplete = true; s.Proof = nil }},
		{"identity incomplete", func(s *snapshot) { s.IdentitiesComplete = false }},
		{"history inconsistent", func(s *snapshot) { s.HistoryConsistent = false }},
		{"history incomplete", func(s *snapshot) { s.HistoryComplete = false }},
		{"audit unstable", func(s *snapshot) { s.AuditStable = false }},
		{"deletion unknown", func(s *snapshot) { s.DeletionSemanticsKnown = false }},
		{"different observation time", func(s *snapshot) { s.ObservedAt = s.ObservedAt.Add(-time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(1)
			tc.edit(&f.snap)
			out := f.runner().advance(context.Background(), f.scope, standardBudget())
			if out.Status != invalidated || f.listCalls != 0 || len(out.Items) != 0 {
				t.Fatalf("unproven input accepted: %+v", out)
			}
		})
	}
	t.Run("nil verifier and source", func(t *testing.T) {
		f := newFixture(1)
		out := newRun(f.scope, f.snap, nil, nil, time.Now).advance(context.Background(), f.scope, standardBudget())
		if out.Status != invalidated || out.Reason != "proof_unavailable" {
			t.Fatalf("nil adapters accepted: %+v", out)
		}
	})
}

func TestOfflineCursorAndSnapshotTamper(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*page)
		resign bool
	}{
		{"cursor does not advance", func(p *page) { p.More, p.Next = true, "" }, true},
		{"malformed terminal cursor", func(p *page) { p.More, p.Next = false, "not-terminal" }, true},
		{"oversized page", func(p *page) {
			for len(p.Items) <= 200 {
				p.Items = append(p.Items, p.Items[0])
			}
		}, true},
		{"same-count replacement", func(p *page) { p.Items[0].Digest[0] ^= 1 }, false},
		{"missing page proof", func(p *page) { p.Proof = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(1)
			p := f.pages[""]
			tc.mutate(&p)
			f.pages[""] = p
			if tc.resign {
				f.sealPages() // valid manifest, structurally invalid page
			}
			out := f.runner().advance(context.Background(), f.scope, standardBudget())
			if out.Status != invalidated || out.Reason != "page_invalid" || len(out.Items) != 0 {
				t.Fatalf("invalid page accepted: %+v", out)
			}
		})
	}
	t.Run("repeated cursor after first page", func(t *testing.T) {
		f := newFixture(201)
		p := f.pages["fixture-cursor-200"]
		p.More, p.Next = true, "fixture-cursor-200"
		f.pages["fixture-cursor-200"] = p
		f.sealPages()
		out, _ := scan(t, f.runner(), f.scope, standardBudget())
		if out.Status != invalidated || out.Reason != "page_invalid" {
			t.Fatalf("repeated cursor accepted: %+v", out)
		}
	})
}

func TestOfflineIdentityBindingAndLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		edit                             func(*fixture)
		wantStatus, wantReason, wantCode string
	}{
		{"missing binding", func(f *fixture) {
			delete(f.bindings, bindingKey{11, 7, 1})
			f.sealPages()
		}, partial, "identity_unproven", "not_checked"},
		{"email reused with different stable subject", func(f *fixture) {
			f.snap.People[0].Subject = "new-owner"
			f.snap.Proof = snapshotSignature(f.scope, f.snap)
		}, partial, "identity_unproven", "not_checked"},
		{"event after history", func(f *fixture) {
			e := f.events[1]
			e.At = f.snap.History[0].TriggeredAt.Add(time.Second)
			f.events[1] = e
			f.rebuildPages(1)
		}, partial, "identity_unproven", "not_checked"},
		{"missing current user", func(f *fixture) { f.snap.People = nil; f.snap.Proof = snapshotSignature(f.scope, f.snap) }, complete, "complete", "no_current_user"},
		{"deleted current user", func(f *fixture) {
			f.snap.People[0].State = "deleted"
			f.snap.Proof = snapshotSignature(f.scope, f.snap)
		}, complete, "complete", "no_current_user"},
		{"duplicate ID", func(f *fixture) {
			f.snap.People = append(f.snap.People, person{ID: 7, Subject: "other", Email: "other@example.invalid", State: "active"})
			f.snap.Proof = snapshotSignature(f.scope, f.snap)
		}, invalidated, "identity_ambiguous", "not_checked"},
		{"duplicate email", func(f *fixture) {
			f.snap.People = append(f.snap.People, person{ID: 8, Subject: "other", Email: "FIXTURE@example.invalid", State: "active"})
			f.snap.Proof = snapshotSignature(f.scope, f.snap)
		}, invalidated, "identity_ambiguous", "not_checked"},
		{"reused subject", func(f *fixture) {
			f.snap.People = append(f.snap.People, person{ID: 8, Subject: f.snap.People[0].Subject, Email: "other@example.invalid", State: "active"})
			f.snap.Proof = snapshotSignature(f.scope, f.snap)
		}, invalidated, "identity_ambiguous", "not_checked"},
		{"unknown deletion state", func(f *fixture) {
			f.snap.People[0].State = "unknown"
			f.snap.Proof = snapshotSignature(f.scope, f.snap)
		}, invalidated, "identity_ambiguous", "not_checked"},
		{"old cache not a proof", func(f *fixture) { f.snap.Proof = []byte("old-cache-source-verified") }, invalidated, "snapshot_rejected", "not_checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(1)
			tc.edit(f)
			out := f.runner().advance(context.Background(), f.scope, standardBudget())
			if out.Status != tc.wantStatus || out.Reason != tc.wantReason {
				t.Fatalf("identity case: %+v", out)
			}
			if tc.wantStatus != complete {
				if len(out.Items) != 0 {
					t.Fatalf("incomplete run disclosed rows: %+v", out)
				}
			} else if len(out.Items) != 1 || out.Items[0].Code != tc.wantCode {
				t.Fatalf("identity result: %+v", out)
			}
		})
	}
}

func TestOfflineCancellationTimeoutAndRedaction(t *testing.T) {
	t.Run("cancellation", func(t *testing.T) {
		f := newFixture(1)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out := f.runner().advance(ctx, f.scope, standardBudget())
		if out.Status != partial || out.Reason != "cancelled" || f.listCalls != 0 {
			t.Fatalf("cancelled: %+v", out)
		}
	})
	t.Run("provider respects deadline", func(t *testing.T) {
		f := newFixture(1)
		f.wait = true
		b := standardBudget()
		b.Duration = 10 * time.Millisecond
		out := f.runner().advance(context.Background(), f.scope, b)
		if out.Status != partial || out.Reason != "timeout" {
			t.Fatalf("timeout: %+v", out)
		}
	})
	t.Run("errors and complete output use whitelist", func(t *testing.T) {
		f := newFixture(1)
		f.failPage = true
		r := f.runner()
		o := r.advance(context.Background(), f.scope, standardBudget())
		f.failPage = false
		o2 := r.advance(context.Background(), f.scope, standardBudget())
		for _, out := range []result{o, o2} {
			payload, err := json.Marshal(out)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{"fixture@example.invalid", "203.0.113.42", "secret-raw-fixture-marker", "private-page-marker", "fixture-stable-subject", "synthetic-fixture-key"} {
				if strings.Contains(string(payload), forbidden) {
					t.Fatalf("sensitive field leaked: %s", forbidden)
				}
			}
			if out.Writes != 0 {
				t.Fatal("business write claimed")
			}
		}
		if o.Reason != "page_unavailable" || o2.Status != complete {
			t.Fatalf("unexpected states: %s, %s", o.Reason, o2.Status)
		}
	})
}
