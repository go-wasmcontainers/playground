package session

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/go-wasmcontainers/playground/internal/composefs"
)

// R1: a refused import leaves the store (and the dashboard's imported project)
// as they were, but the session forgets the project: the still-held project
// can no longer be exported, and the UI was never told.
func TestReviewRefusedImportKeepsFilesButForgetsProject(t *testing.T) {
	var r rec
	s := noEngine()
	if msg := s.ImportCompose(context.Background(), demoFiles(), r.report()); msg != "" {
		t.Fatal(msg)
	}
	r = rec{}
	s.ImportCompose(context.Background(), []composefs.File{{Name: "my compose.yaml", Data: []byte(demoFile)}}, r.report())
	if len(r.imported) != 0 {
		t.Logf("dashboard told imported=%q", r.imported)
	} else {
		t.Logf("dashboard NOT told: its imported project stays %q", "demo")
	}
	if !s.HasCompose() {
		t.Fatal("store lost files")
	}
	if _, err := s.ExportCompose(context.Background(), "demo", r.report()); err != nil {
		t.Errorf("demo files still held and still shown as imported, export refused: %v", err)
	}
}

// R2: two concurrent imports (two quick drops) can leave imp naming one
// project while the store holds the other's files.
func TestReviewConcurrentImportsDisagree(t *testing.T) {
	a := []composefs.File{{Name: "compose.yaml", Data: []byte("name: aaa\nservices:\n  web:\n    image: hello\n")}}
	b := []composefs.File{{Name: "compose.yaml", Data: []byte("name: bbb\nservices:\n  api:\n    image: hello\n")}}
	for i := 0; i < 300; i++ {
		s := noEngine()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); s.ImportCompose(context.Background(), a, ComposeReport{}) }()
		go func() { defer wg.Done(); s.ImportCompose(context.Background(), b, ComposeReport{}) }()
		wg.Wait()
		var out bytes.Buffer
		s.Run(context.Background(), "wctr compose config", &out)
		held := projectOf(out.String())
		if imp := s.imp.get(); imp != held {
			text, err := s.ExportCompose(context.Background(), imp, ComposeReport{})
			t.Fatalf("iteration %d: imp=%q, store holds %q; export(%q) err=%v body has name bbb/api=%v", i, imp, held, imp, err, strings.Contains(text, "api"))
		}
	}
}
