package session

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-wasmcontainers/playground/internal/composefs"
)

// Two imports never interleave their store write, preview and project, and a
// slow report holds nothing: A is stopped in its Done report, which runs with
// the lock released, so B imports meanwhile. A's project was set before its
// report, so after A then B the project is B's, over B's files.
func TestSlowReportDoesNotBlockTheNextImport(t *testing.T) {
	a := []composefs.File{{Name: "compose.yaml", Data: []byte("name: aaa\nservices:\n  web:\n    image: hello\n")}}
	b := []composefs.File{{Name: "compose.yaml", Data: []byte("name: bbb\nservices:\n  api:\n    image: hello\n")}}
	s := noEngine()

	inA, release := make(chan struct{}), make(chan struct{})
	repA := ComposeReport{Done: func([]string, string) { close(inA); <-release }}
	bImported := make(chan string, 1)
	repB := ComposeReport{Imported: func(p string) { bImported <- p }}

	doneA, doneB := make(chan struct{}), make(chan struct{})
	go func() { defer close(doneA); s.ImportCompose(context.Background(), a, repA) }()
	<-inA
	if got := s.imp.get(); got != "aaa" {
		t.Fatalf("while A is in its report, the project is %q", got)
	}
	go func() { defer close(doneB); s.ImportCompose(context.Background(), b, repB) }()

	// B's import returns while A's report is still under way; its own reports
	// wait their turn, so the view never hears them before A's.
	select {
	case <-doneB:
	case <-time.After(10 * time.Second):
		t.Fatal("B is blocked behind A's report: the report runs under the lock")
	}
	if got := s.imp.get(); got != "bbb" {
		t.Fatalf("B returned but the project is %q", got)
	}
	close(release)
	<-doneA
	select {
	case p := <-bImported:
		if p != "bbb" {
			t.Fatalf("B imported %q", p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("B's report was never delivered")
	}
	if got, held := s.imp.get(), "bbb"; got != held {
		t.Fatalf("after A then B, project %q, files of %q", got, held)
	}
	if _, err := s.ExportCompose(context.Background(), "bbb", ComposeReport{}); err != nil {
		t.Fatalf("export of the last import: %v", err)
	}
}

// A report that re-enters the session (an export, an import, a read) used to
// wait for a lock its own caller held. Run under -race.
func TestReportsMayReenterTheSession(t *testing.T) {
	files := []composefs.File{{Name: "compose.yaml", Data: []byte("name: aaa\nservices:\n  web:\n    image: hello\n")}}
	s := noEngine()
	ctx := context.Background()

	var exported, reimported bool
	var exportErr error
	rep := ComposeReport{
		Imported: func(p string) {
			if p == "" {
				return
			}
			// Re-entering the export from the import's own report.
			_, exportErr = s.ExportCompose(ctx, p, ComposeReport{})
			exported = true
		},
		Done: func([]string, string) {
			if !s.HasCompose() {
				t.Error("the files are not held when the report runs")
			}
			if !reimported {
				reimported = true
				s.ImportCompose(ctx, files, ComposeReport{})
			}
		},
	}

	finished := make(chan struct{})
	go func() { defer close(finished); s.ImportCompose(ctx, files, rep) }()
	select {
	case <-finished:
	case <-time.After(20 * time.Second):
		t.Fatal("deadlock: an import whose report re-enters the session never returns")
	}
	if !exported || exportErr != nil {
		t.Fatalf("re-entrant export: ran=%v err=%v", exported, exportErr)
	}
	if !reimported {
		t.Fatal("the Done report did not run")
	}

	// And an export's own report.
	done := make(chan struct{})
	var exportDone bool
	go func() {
		defer close(done)
		s.ExportCompose(ctx, "aaa", ComposeReport{Done: func([]string, string) {
			exportDone = true
			s.ImportCompose(ctx, files, ComposeReport{})
		}})
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("deadlock: an export whose report re-enters the session never returns")
	}
	if !exportDone {
		t.Fatal("the export's Done report did not run")
	}
}

// An import whose reports are delayed past a later import's must not tell the
// view about its project last: the view would show "aaa" over bbb's files.
// A is held in its first report (as a descheduled goroutine would be); B
// imports and reports; A resumes and its remaining reports are dropped.
func TestSupersededImportReportsAreDropped(t *testing.T) {
	a := []composefs.File{{Name: "compose.yaml", Data: []byte("name: aaa\nservices:\n  web:\n    image: hello\n")}}
	b := []composefs.File{{Name: "compose.yaml", Data: []byte("name: bbb\nservices:\n  api:\n    image: hello\n")}}
	s := noEngine()
	ctx := context.Background()
	var mu sync.Mutex
	var told []string
	note := func(p string) { mu.Lock(); told = append(told, p); mu.Unlock() }
	gate, entered := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	afterImportUnlock = func() {
		// Only the first import (A) waits; Once.Do would block B behind it.
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-gate
		}
	}
	t.Cleanup(func() { afterImportUnlock = nil })
	repA := ComposeReport{Imported: note, Done: func([]string, string) { note("A-done") }}
	repB := ComposeReport{Imported: note, Done: func([]string, string) { note("B-done") }}
	finished := make(chan struct{})
	go func() { defer close(finished); s.ImportCompose(ctx, a, repA) }()
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("import A never reached its report")
	}
	s.ImportCompose(ctx, b, repB)
	close(gate)
	select {
	case <-finished:
	case <-time.After(20 * time.Second):
		t.Fatal("import A never returned")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(told) == 0 || told[len(told)-1] != "B-done" {
		t.Errorf("the view was told %v; the last report must be B's", told)
	}
	for _, x := range told {
		if x == "A-done" {
			t.Errorf("a superseded import's Done report was made: %v", told)
		}
	}
	if got := s.imp.get(); got != "bbb" {
		t.Errorf("session holds %q, want bbb", got)
	}
}
