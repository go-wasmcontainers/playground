package session

import (
	"context"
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

	select {
	case p := <-bImported:
		if p != "bbb" {
			t.Fatalf("B imported %q", p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("B is blocked behind A's report: the report runs under the lock")
	}
	<-doneB
	close(release)
	<-doneA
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
	go func() {
		defer close(done)
		s.ExportCompose(ctx, "aaa", ComposeReport{Done: func([]string, string) {
			s.ImportCompose(ctx, files, ComposeReport{})
		}})
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("deadlock: an export whose report re-enters the session never returns")
	}
}
