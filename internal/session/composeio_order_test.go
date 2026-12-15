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
	sawA := false
	for _, x := range told {
		if x == "imported:aaa" {
			sawA = true
		}
	}
	if !sawA {
		t.Errorf("the view was never told the project the session holds (told %v)", told)
	}
}
