package session

import (
	"context"
	"testing"
	"time"

	"github.com/go-wasmcontainers/playground/internal/composefs"
)

// Two imports never interleave: B cannot write its files and project while A
// sits between its preview and its project, so A's project is never left over
// B's files. A is stopped in its Done report (inside the import); B is started
// meanwhile and must not report until A is let go.
func TestImportsAreSerialised(t *testing.T) {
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
	go func() { defer close(doneB); s.ImportCompose(context.Background(), b, repB) }()

	select {
	case p := <-bImported:
		t.Fatalf("B imported %q while A was still importing", p)
	case <-time.After(200 * time.Millisecond):
	}
	if got := s.imp.get(); got != "aaa" {
		t.Fatalf("while A is in its report, the project is %q", got)
	}
	close(release)
	<-doneA
	<-doneB
	if got, held := s.imp.get(), "bbb"; got != held {
		t.Fatalf("after A then B, project %q, files of %q", got, held)
	}
	if _, err := s.ExportCompose(context.Background(), "bbb", ComposeReport{}); err != nil {
		t.Fatalf("export of the last import: %v", err)
	}
}
