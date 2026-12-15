package session

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-wasmcontainers/playground/internal/composefs"
)

// A report already under way when a later import is accepted cannot be
// recalled, but it must not be the LAST the view hears: the later import's
// reports are delivered after it, so the view ends on the project the session
// holds. (Reviewer B's repro: it failed 5/5 when check and delivery were two
// steps.)
func TestStaleImportedReportDoesNotWin(t *testing.T) {
	a := []composefs.File{{Name: "compose.yaml", Data: []byte("name: aaa\nservices:\n  web:\n    image: hello\n")}}
	b := []composefs.File{{Name: "compose.yaml", Data: []byte("name: bbb\nservices:\n  api:\n    image: hello\n")}}
	s := noEngine()
	var mu sync.Mutex
	var ui string
	gate, entered := make(chan struct{}), make(chan struct{})
	repA := ComposeReport{Imported: func(p string) {
		close(entered)
		<-gate
		mu.Lock()
		ui = p
		mu.Unlock()
	}}
	repB := ComposeReport{Imported: func(p string) { mu.Lock(); ui = p; mu.Unlock() }}
	done := make(chan struct{})
	go func() { defer close(done); s.ImportCompose(context.Background(), a, repA) }()
	<-entered
	s.ImportCompose(context.Background(), b, repB)
	close(gate)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if ui != s.imp.get() {
		t.Errorf("view told %q last, session holds %q", ui, s.imp.get())
	}
}

// A refused import is refused before a byte was kept: the import that holds
// the files keeps its reports. (Reviewer A's repro: the refusal bumped the
// generation and cancelled them.)
func TestRefusedImportKeepsTheLiveImportsReports(t *testing.T) {
	a := []composefs.File{{Name: "compose.yaml", Data: []byte("name: aaa\nservices:\n  web:\n    image: hello\n")}}
	bad := []composefs.File{{Name: "../escape.yaml", Data: []byte("x")}}
	s := noEngine()
	var mu sync.Mutex
	var told []string
	gate, entered := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	afterImportUnlock = func() {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-gate
		}
	}
	t.Cleanup(func() { afterImportUnlock = nil })
	rep := ComposeReport{
		Imported: func(p string) { mu.Lock(); told = append(told, "imported:"+p); mu.Unlock() },
		Failed:   func(string) { mu.Lock(); told = append(told, "failed"); mu.Unlock() },
		Done:     func([]string, string) { mu.Lock(); told = append(told, "done"); mu.Unlock() },
	}
	done := make(chan struct{})
	go func() { defer close(done); s.ImportCompose(context.Background(), a, rep) }()
	<-entered
	if msg := s.ImportCompose(context.Background(), bad, rep); msg == "" {
		t.Fatal("the bad import was not refused")
	}
	close(gate)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if s.imp.get() != "aaa" {
		t.Fatalf("session holds %q, want aaa", s.imp.get())
	}
	sawA, sawDone, sawFailed := false, false, false
	for _, x := range told {
		sawA = sawA || x == "imported:aaa"
		sawDone = sawDone || x == "done"
		sawFailed = sawFailed || x == "failed"
	}
	if !sawA || !sawDone || !sawFailed {
		t.Errorf("want the live import's reports and the refusal's, told %v", told)
	}
}

// An export's document is of the project it was made over: once a later import
// is accepted the export's Done report is dropped, so the view is never told
// project aaa's document after it was told bbb's.
func TestSupersededExportDoneIsDropped(t *testing.T) {
	a := []composefs.File{{Name: "compose.yaml", Data: []byte("name: aaa\nservices:\n  web:\n    image: hello\n")}}
	b := []composefs.File{{Name: "compose.yaml", Data: []byte("name: bbb\nservices:\n  api:\n    image: hello\n")}}
	s := noEngine()
	ctx := context.Background()
	var mu sync.Mutex
	var told []string
	note := func(x string) { mu.Lock(); told = append(told, x); mu.Unlock() }
	if msg := s.ImportCompose(ctx, a, ComposeReport{}); msg != "" {
		t.Fatal(msg)
	}
	gate, entered := make(chan struct{}), make(chan struct{})
	afterExportUnlock = func() { close(entered); <-gate }
	t.Cleanup(func() { afterExportUnlock = nil })
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := s.ExportCompose(ctx, "aaa", ComposeReport{Done: func(_ []string, d string) { note("export:" + d) }}); err != nil {
			t.Error(err)
		}
	}()
	<-entered
	afterExportUnlock = nil
	if msg := s.ImportCompose(ctx, b, ComposeReport{Imported: note}); msg != "" {
		t.Fatal(msg)
	}
	close(gate)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(told) != 1 || told[0] != "bbb" {
		t.Errorf("view told %q, want only [bbb]", told)
	}
}

// A report that panics strands nothing: the reports queued behind it are still
// made, the panic is raised again in the delivering goroutine, and a later
// operation delivers normally.
func TestPanickingReportStrandsNothing(t *testing.T) {
	a := []composefs.File{{Name: "compose.yaml", Data: []byte("name: aaa\nservices:\n  web:\n    image: hello\n")}}
	s := noEngine()
	var mu sync.Mutex
	var told []string
	note := func(x string) { mu.Lock(); told = append(told, x); mu.Unlock() }
	rep := ComposeReport{
		Imported: func(string) { panic("boom") },
		Done:     func([]string, string) { note("done") },
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		s.ImportCompose(context.Background(), a, rep)
	}()
	mu.Lock()
	if len(told) != 1 || told[0] != "done" {
		t.Errorf("after the panic, told %q, want [done]", told)
	}
	mu.Unlock()
	s.ImportCompose(context.Background(), a, ComposeReport{Done: func([]string, string) { note("again") }})
	mu.Lock()
	defer mu.Unlock()
	if len(told) != 2 || told[1] != "again" {
		t.Errorf("a later import was not delivered: %q", told)
	}
}
