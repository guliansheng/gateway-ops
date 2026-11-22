package offlineproofpreview

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These test-only wrappers never contact a network or storage service.
type blockingSource struct {
	base    *fixture
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
	once    sync.Once
	active  atomic.Int32
	maximum atomic.Int32
	calls   atomic.Int32
}

func (b *blockingSource) list(_ context.Context, _ scope, cursor string) (page, error) {
	b.calls.Add(1)
	n := b.active.Add(1)
	for old := b.maximum.Load(); n > old && !b.maximum.CompareAndSwap(old, n); old = b.maximum.Load() {
	}
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release // intentionally ignores context: tests the one-callback limit
	b.active.Add(-1)
	b.once.Do(func() { close(b.done) })
	return b.base.pages[cursor], nil
}

func (b *blockingSource) detail(c context.Context, s scope, id int64) (event, error) {
	return b.base.detail(c, s, id)
}

// deadlineDetail always runs until its context expires. It proves that timeout
// attempts are charged even though no response/error arrives before the limit.
type deadlineDetail struct {
	*fixture
	calls atomic.Int32
}

func (d *deadlineDetail) detail(ctx context.Context, _ scope, _ int64) (event, error) {
	d.calls.Add(1)
	<-ctx.Done()
	return event{}, ctx.Err()
}

type revokingOnBinding struct{ *fixture }

func (v *revokingOnBinding) verifyBinding(c context.Context, s scope, h historical, p person, e event) (bool, error) {
	ok, err := v.fixture.verifyBinding(c, s, h, p, e)
	v.revoked = true // model revocation after the final successful binding
	return ok, err
}

type expiringOnDetail struct {
	*fixture
	expire func()
}

func (v *expiringOnDetail) verifyDetail(c context.Context, s scope, sum summary, e event) error {
	err := v.fixture.verifyDetail(c, s, sum, e)
	v.expire()
	return err
}

type interruptingVerifier struct {
	*fixture
	count int
}

func (v *interruptingVerifier) verifySnapshot(c context.Context, s scope, snap snapshot) error {
	v.count++
	if v.count == 2 { // only the final recheck is interrupted
		<-c.Done()
		return c.Err()
	}
	return v.fixture.verifySnapshot(c, s, snap)
}

func TestOfflineSnapshotManifestCannotMixIndependentlySignedPages(t *testing.T) {
	f := newFixture(201)
	r := f.runner()
	out := r.advance(context.Background(), f.scope, budget{Pages: 1, Details: 200, Duration: time.Second})
	if out.Status != partial || out.Processed != 200 || out.Reason != "page_budget" {
		t.Fatalf("first page: %+v", out)
	}
	// Simulate a newly signed replacement page under the old version; a page
	// signature alone is insufficient without membership in the first manifest.
	cursor := "fixture-cursor-200"
	p := f.pages[cursor]
	p.Items = append([]summary(nil), p.Items...)
	p.Items[0].Digest[0] ^= 1
	p.Proof = pageSignature(f.scope, f.snap.AuditCommitment, cursor, p)
	f.pages[cursor] = p
	out = r.advance(context.Background(), f.scope, standardBudget())
	if out.Status != invalidated || out.Reason != "page_invalid" || len(out.Items) != 0 {
		t.Fatalf("mixed snapshot accepted: %+v", out)
	}
}

func TestOfflineFinalAuthorityAndExpiryRechecked(t *testing.T) {
	t.Run("revoked before complete", func(t *testing.T) {
		f := newFixture(1)
		v := &revokingOnBinding{fixture: f}
		out := newRun(f.scope, f.snap, v, f, func() time.Time { return f.scope.AsOf.Add(time.Minute) }).advance(context.Background(), f.scope, standardBudget())
		if out.Status != invalidated || out.Reason != "snapshot_rejected" || len(out.Items) != 0 {
			t.Fatalf("revocation accepted: %+v", out)
		}
	})
	t.Run("expired before complete", func(t *testing.T) {
		f := newFixture(1)
		now := f.scope.AsOf.Add(time.Minute)
		v := &expiringOnDetail{fixture: f, expire: func() { now = f.scope.Expires }}
		out := newRun(f.scope, f.snap, v, f, func() time.Time { return now }).advance(context.Background(), f.scope, standardBudget())
		if out.Status != invalidated || out.Reason != "snapshot_unproven" || len(out.Items) != 0 {
			t.Fatalf("expired scope accepted: %+v", out)
		}
	})
	t.Run("timeout at final check can resume without reread", func(t *testing.T) {
		f := newFixture(1)
		v := &interruptingVerifier{fixture: f}
		r := newRun(f.scope, f.snap, v, f, func() time.Time { return f.scope.AsOf.Add(time.Minute) })
		b := standardBudget()
		b.Duration = 20 * time.Millisecond
		out := r.advance(context.Background(), f.scope, b)
		if out.Status != partial || out.Reason != "timeout" || len(out.Items) != 0 {
			t.Fatalf("final timeout: %+v", out)
		}
		out = r.advance(context.Background(), f.scope, standardBudget())
		if out.Status != complete || f.listCalls != 1 || f.detailCalls[1] != 1 {
			t.Fatalf("final retry re-read: %+v", out)
		}
	})
}

func TestOfflineStuckCallbackDoesNotAccumulate(t *testing.T) {
	f := newFixture(1)
	b := &blockingSource{base: f, entered: make(chan struct{}, 1), release: make(chan struct{}), done: make(chan struct{})}
	r := newRun(f.scope, f.snap, f, b, func() time.Time { return f.scope.AsOf.Add(time.Minute) })
	budget := standardBudget()
	budget.Duration = 30 * time.Millisecond
	first := r.advance(context.Background(), f.scope, budget)
	if first.Status != partial || first.Reason != "timeout" {
		t.Fatalf("first timeout: %+v", first)
	}
	select {
	case <-b.entered:
	default:
		t.Fatal("source never entered")
	}
	for i := 0; i < 3; i++ {
		out := r.advance(context.Background(), f.scope, budget)
		if out.Status != partial || out.Reason != "timeout" {
			t.Fatalf("retry %d: %+v", i, out)
		}
	}
	if b.calls.Load() != 1 || b.maximum.Load() != 1 {
		t.Fatalf("callbacks accumulated: calls=%d maximum=%d", b.calls.Load(), b.maximum.Load())
	}
	close(b.release)
	select {
	case <-b.done:
	case <-time.After(time.Second):
		t.Fatal("fixture did not return")
	}
	// A late result is discarded; subsequent attempts still revalidate and can
	// finish with a fresh callback. A permanently stuck callback cannot recover.
	out := r.advance(context.Background(), f.scope, standardBudget())
	if out.Status != complete || b.calls.Load() != 2 {
		t.Fatalf("failed after release: %+v", out)
	}
}

func TestOfflineTimedOutDetailIsChargedToRetryLimit(t *testing.T) {
	f := newFixture(1)
	src := &deadlineDetail{fixture: f}
	r := newRun(f.scope, f.snap, f, src, func() time.Time { return f.scope.AsOf.Add(time.Minute) })
	b := standardBudget()
	b.Duration = 30 * time.Millisecond
	for i := 0; i < maxAttempts; i++ {
		out := r.advance(context.Background(), f.scope, b)
		if out.Status != partial || out.Reason != "timeout" || len(out.Items) != 0 {
			t.Fatalf("timeout attempt %d: %+v", i, out)
		}
	}
	out := r.advance(context.Background(), f.scope, standardBudget())
	if out.Status != partial || out.Reason != "retry_exhausted" || src.calls.Load() != maxAttempts || len(out.Items) != 0 {
		t.Fatalf("timeout retries were not capped: %+v calls=%d", out, src.calls.Load())
	}
}

func TestOfflineConcurrentWaitHasOwnDeadline(t *testing.T) {
	f := newFixture(1)
	b := &blockingSource{base: f, entered: make(chan struct{}, 1), release: make(chan struct{}), done: make(chan struct{})}
	r := newRun(f.scope, f.snap, f, b, func() time.Time { return f.scope.AsOf.Add(time.Minute) })
	defer func() {
		select {
		case <-b.release:
		default:
			close(b.release)
		}
	}()
	first := make(chan result, 1)
	go func() { first <- r.advance(context.Background(), f.scope, standardBudget()) }()
	select {
	case <-b.entered:
	case <-time.After(time.Second):
		t.Fatal("first call did not enter source")
	}
	short := standardBudget()
	short.Duration = 25 * time.Millisecond
	before := time.Now()
	out := r.advance(context.Background(), f.scope, short)
	if out.Status != partial || out.Reason != "timeout" || len(out.Items) != 0 || time.Since(before) > time.Second {
		t.Fatalf("waiting call ignored own deadline: %+v", out)
	}
	close(b.release)
	select {
	case out = <-first:
		if out.Status != complete || b.maximum.Load() != 1 {
			t.Fatalf("serialized first call: %+v", out)
		}
	case <-time.After(time.Second):
		t.Fatal("first call did not finish after release")
	}
}

func TestOfflineDetachedSnapshotAndBounds(t *testing.T) {
	t.Run("caller mutation cannot mutate accepted snapshot", func(t *testing.T) {
		f := newFixture(1)
		snap := copySnapshot(f.snap)
		r := newRun(f.scope, snap, f, f, func() time.Time { return f.scope.AsOf.Add(time.Minute) })
		snap.People[0].Subject = "tampered"
		snap.History[0].UserID = 999
		snap.Proof[0] ^= 1
		out := r.advance(context.Background(), f.scope, standardBudget())
		if out.Status != complete || out.Items[0].UserID != 7 {
			t.Fatalf("caller mutation reached run: %+v", out)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(*snapshot)
	}{
		{"too many identities", func(s *snapshot) { s.People = make([]person, maxIdentities+1) }},
		{"too many rows", func(s *snapshot) { s.History = make([]historical, maxHistoryRows+1) }},
		{"proof too large", func(s *snapshot) { s.Proof = make([]byte, maxProofBytes+1) }},
		{"identity text too large", func(s *snapshot) { s.People[0].Email = strings.Repeat("x", maxTextBytes+1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(1)
			tc.edit(&f.snap)
			o := f.runner().advance(context.Background(), f.scope, standardBudget())
			if o.Status != invalidated || o.Reason != "snapshot_limit" || len(o.Items) != 0 {
				t.Fatalf("accepted: %+v", o)
			}
		})
	}
	t.Run("page ceiling", func(t *testing.T) {
		f := newFixture(1)
		r := f.runner()
		r.pageCount = maxPagesPerRun
		out := r.advance(context.Background(), f.scope, standardBudget())
		if out.Status != invalidated || out.Reason != "run_limit" || f.listCalls != 0 {
			t.Fatalf("page cap: %+v", out)
		}
	})
	t.Run("event ceiling", func(t *testing.T) {
		f := newFixture(1)
		r := f.runner()
		for i := 0; i < maxEventsPerRun; i++ {
			r.seen[int64(100+i)] = [32]byte{}
		}
		out := r.advance(context.Background(), f.scope, standardBudget())
		if out.Status != invalidated || out.Reason != "run_limit" || f.detailCalls[1] != 0 {
			t.Fatalf("event cap: %+v", out)
		}
	})
}

func TestOfflineBadDetailAndPartialCannotProduceConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*event)
	}{
		{"missing action", func(e *event) { e.Action = "" }}, {"missing time", func(e *event) { e.At = time.Time{} }},
		{"failed action", func(e *event) { e.Success = false }}, {"bad address", func(e *event) { e.Address = "not-an-ip" }},
		{"missing subject", func(e *event) { e.Subject = "" }}, {"body limit", func(e *event) { e.RawDetail = strings.Repeat("x", maxTextBytes+1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(1)
			e := f.events[1]
			tc.edit(&e)
			f.events[1] = e
			f.rebuildPages(1)
			out := f.runner().advance(context.Background(), f.scope, standardBudget())
			if out.Status != invalidated || out.Reason != "detail_invalid" || len(out.Items) != 0 {
				t.Fatalf("bad detail accepted: %+v", out)
			}
		})
	}
	t.Run("missing detail with another candidate", func(t *testing.T) {
		f := newFixture(2)
		e := f.events[1]
		e.Subject = f.snap.People[0].Subject
		f.events[1] = e
		f.bindings[bindingKey{11, 7, 1}] = true
		f.rebuildPages(2)
		f.failDetail[2] = 1
		out := f.runner().advance(context.Background(), f.scope, standardBudget())
		if out.Status != partial || out.Reason != "detail_unavailable" || len(out.Items) != 0 {
			t.Fatalf("partial promoted: %+v", out)
		}
	})
	t.Run("unproven candidate cannot be hidden by a confirmed candidate", func(t *testing.T) {
		for _, unprovenID := range []int64{1, 2} {
			f := newFixture(2)
			e := f.events[1]
			e.Subject = f.snap.People[0].Subject
			f.events[1] = e
			f.bindings[bindingKey{11, 7, 1}] = true
			delete(f.bindings, bindingKey{11, 7, unprovenID})
			f.rebuildPages(2)
			out := f.runner().advance(context.Background(), f.scope, standardBudget())
			if out.Status != partial || out.Reason != "identity_unproven" || len(out.Items) != 0 {
				t.Fatalf("unproven candidate %d was promoted: %+v", unprovenID, out)
			}
		}
	})
	t.Run("different manifest", func(t *testing.T) {
		f := newFixture(1)
		f.snap.AuditCommitment[0] ^= 1
		f.snap.Proof = snapshotSignature(f.scope, f.snap)
		out := f.runner().advance(context.Background(), f.scope, standardBudget())
		if out.Status != invalidated || out.Reason != "page_invalid" {
			t.Fatalf("unbound manifest accepted: %+v", out)
		}
	})
}

// Compile-time assertion: synthetic wrappers implement only fixture contracts.
var _ source = (*blockingSource)(nil)
var _ source = (*deadlineDetail)(nil)
var _ verifier = (*revokingOnBinding)(nil)
var _ verifier = (*expiringOnDetail)(nil)
var _ verifier = (*interruptingVerifier)(nil)
