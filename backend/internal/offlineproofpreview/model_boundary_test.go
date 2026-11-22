package offlineproofpreview

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// Boundary assertions cover exactly the current test-only directory. They do
// not certify the repository or an eventual real-world adapter.
func restrictedOSCalls(file *ast.File) ([]string, error) {
	osNames := make(map[string]bool)
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, err
		}
		localName := filepath.Base(importPath)
		if imp.Name != nil {
			localName = imp.Name.Name
		}
		if localName == "." || localName == "_" {
			return nil, fmt.Errorf("dot and blank imports are not permitted")
		}
		if importPath == "os" {
			osNames[localName] = true
		}
	}
	var calls []string
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := selector.X.(*ast.Ident)
		if ok && osNames[ident.Name] && selector.Sel.Name != "ReadDir" {
			calls = append(calls, selector.Sel.Name)
		}
		return true
	})
	return calls, nil
}

func TestOfflineDetectsAliasedOSCalls(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "alias_test.go", `package sample
import filesystem "os"
func write() { _ = filesystem.WriteFile("x", nil, 0600) }`, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := restrictedOSCalls(file)
	if err != nil || !reflect.DeepEqual(calls, []string{"WriteFile"}) {
		t.Fatalf("aliased os write escaped boundary check: calls=%v err=%v", calls, err)
	}

	dotImport, err := parser.ParseFile(token.NewFileSet(), "dot_test.go", `package sample
import . "os"
func write() { _ = WriteFile("x", nil, 0600) }`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restrictedOSCalls(dotImport); err == nil {
		t.Fatal("dot import escaped boundary check")
	}
}

func TestOfflineDirectoryIsTestOnlyAndImportsAreWhitelisted(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"context": true, "crypto/hmac": true, "crypto/sha256": true,
		"encoding/json": true, "errors": true, "fmt": true, "go/ast": true,
		"go/parser": true, "go/token": true, "net/netip": true, "os": true,
		"path/filepath": true, "reflect": true, "sort": true, "strconv": true,
		"strings": true, "sync": true, "sync/atomic": true, "testing": true,
		"time": true,
	}
	for _, entry := range entries {
		if entry.IsDir() {
			t.Fatalf("unexpected subdirectory %q", entry.Name())
		}
		if filepath.Ext(entry.Name()) != ".go" || len(entry.Name()) < len("_test.go") || entry.Name()[len(entry.Name())-len("_test.go"):] != "_test.go" {
			t.Fatalf("unexpected non-test file %q", entry.Name())
		}
		file, err := parser.ParseFile(token.NewFileSet(), entry.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if file.Name.Name != "offlineproofpreview" {
			t.Fatalf("unexpected package in %s", entry.Name())
		}
		for _, imp := range file.Imports {
			name, err := strconv.Unquote(imp.Path.Value)
			if err != nil || !allowed[name] {
				t.Fatalf("unexpected import %q in %s", imp.Path.Value, entry.Name())
			}
		}
		// Direct writes or process execution require more imports or these APIs.
		// ReadDir and parser.ParseFile are restricted to this test directory.
		calls, err := restrictedOSCalls(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range calls {
			t.Errorf("unexpected os.%s in %s", name, entry.Name())
		}
	}
}

func TestOfflineOneCallAndBatchedResultsAgree(t *testing.T) {
	const count = 173 // below the per-call 200-detail hard limit
	f := newFixture(count)
	once := f.runner().advance(context.Background(), f.scope, standardBudget())
	if once.Status != complete || once.Processed != count || len(once.Items) != 1 || once.Items[0].Reference != count {
		t.Fatalf("single call incomplete: %+v", once)
	}
	f2 := newFixture(count)
	b := standardBudget()
	b.Details = 17
	resumed, calls := scan(t, f2.runner(), f2.scope, b)
	if calls < 2 || !reflect.DeepEqual(once, resumed) {
		t.Fatalf("batched result differs: calls=%d once=%+v resumed=%+v", calls, once, resumed)
	}
}

func TestOfflineBindingChangesInvalidateCachedCandidates(t *testing.T) {
	f := newFixture(201)
	e := f.events[1]
	e.Subject = f.snap.People[0].Subject
	f.events[1] = e
	f.bindings[bindingKey{11, 7, 1}] = true
	delete(f.bindings, bindingKey{11, 7, 201})
	f.rebuildPages(201)
	r := f.runner()
	b := standardBudget()
	b.Details = 1
	out := r.advance(context.Background(), f.scope, b)
	if out.Status != partial || out.Processed != 1 || len(out.Items) != 0 {
		t.Fatalf("expected committed in-memory candidate only: %+v", out)
	}
	delete(f.bindings, bindingKey{11, 7, 1}) // simulated authority changed without a new attestation
	out = r.advance(context.Background(), f.scope, standardBudget())
	if out.Status != invalidated || out.Reason != "snapshot_rejected" || len(out.Items) != 0 {
		t.Fatalf("changed authority accepted: %+v", out)
	}
}

func TestOfflineConfirmedConflictingCandidatesFailClosed(t *testing.T) {
	f := newFixture(2)
	e := f.events[1]
	e.Subject = f.snap.People[0].Subject
	f.events[1] = e
	f.bindings[bindingKey{11, 7, 1}] = true
	f.rebuildPages(2)
	out := f.runner().advance(context.Background(), f.scope, standardBudget())
	if out.Status != invalidated || out.Reason != "identity_conflict" || len(out.Items) != 0 {
		t.Fatalf("conflicting registrations accepted: %+v", out)
	}
}

func TestOfflineNoCurrentUserRequiresCompleteProjection(t *testing.T) {
	for _, mode := range []string{"incomplete", "unknown deletion"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(1)
			f.snap.People = nil
			if mode == "incomplete" {
				f.snap.IdentitiesComplete = false
			} else {
				f.snap.DeletionSemanticsKnown = false
			}
			f.snap.Proof = snapshotSignature(f.scope, f.snap)
			out := f.runner().advance(context.Background(), f.scope, standardBudget())
			if out.Status != invalidated || out.Reason != "snapshot_unproven" || len(out.Items) != 0 {
				t.Fatalf("missing person incorrectly proved absent: %+v", out)
			}
		})
	}
}

func TestOfflineResultUsesExactWhitelist(t *testing.T) {
	f := newFixture(1)
	out := f.runner().advance(context.Background(), f.scope, standardBudget())
	if out.Status != complete || out.Writes != 0 || len(out.Items) != 1 || out.Items[0].WouldWrite {
		t.Fatalf("unexpected result: %+v", out)
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	assertKeys := func(m map[string]json.RawMessage, allowed map[string]bool) {
		t.Helper()
		for key := range m {
			if !allowed[key] {
				t.Fatalf("unexpected output key %q", key)
			}
		}
	}
	assertKeys(root, map[string]bool{"status": true, "reason": true, "stage": true, "processed": true, "writes": true, "items": true})
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(root["items"], &items); err != nil || len(items) != 1 {
		t.Fatalf("unexpected items: %v", err)
	}
	assertKeys(items[0], map[string]bool{"log_id": true, "user_id": true, "code": true, "source": true, "reference_id": true, "would_write": true})
}

func TestOfflinePageBudgetAndStageRemainBounded(t *testing.T) {
	f := newFixture(201)
	r := f.runner()
	b := budget{Pages: 1, Details: 200, Duration: time.Second}
	first := r.advance(context.Background(), f.scope, b)
	second := r.advance(context.Background(), f.scope, b)
	if first.Status != partial || first.Reason != "page_budget" || second.Status != complete || second.Stage <= first.Stage {
		t.Fatalf("unexpected stages or budget: first=%+v second=%+v", first, second)
	}
	if f.listCalls != 2 || f.detailCalls[201] != 1 {
		t.Fatalf("unexpected provider calls")
	}
}
