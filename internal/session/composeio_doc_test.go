package session

import (
	"context"
	"strings"
	"testing"
)

func TestCapWriterKeepsWholeOrNotesTheExcess(t *testing.T) {
	c := &capWriter{max: 10}
	if n, err := c.Write([]byte("12345")); n != 5 || err != nil || c.over {
		t.Fatalf("first write: %d %v over=%v", n, err, c.over)
	}
	if _, err := c.Write([]byte("67890")); err != nil || c.over || c.buf.String() != "1234567890" {
		t.Fatalf("exactly the max: over=%v kept %q", c.over, c.buf.String())
	}
	if n, err := c.Write([]byte("x")); n != 1 || err != nil || !c.over {
		t.Fatalf("one over: %d %v over=%v", n, err, c.over)
	}
	if c.buf.String() != "1234567890" {
		t.Fatalf("an excess write changed what was kept: %q", c.buf.String())
	}
	if n, _ := c.Write(nil); n != 0 || c.buf.String() != "1234567890" {
		t.Fatalf("after the excess nothing is kept: %q", c.buf.String())
	}
}

func TestTidy(t *testing.T) {
	if got := tidy("  a\x00b\nc‮d\x1b[31m  "); got != "a b cd [31m" {
		t.Errorf("tidy = %q", got)
	}
	long := tidy(strings.Repeat("é", 500))
	if len(long) > 410 || !strings.HasSuffix(long, "...") {
		t.Errorf("long: %d bytes, %q", len(long), long[len(long)-10:])
	}
}

// A document over the bound is refused, as the preview and as the export,
// never cut and never reported as a project-less success.
func TestDocumentOverTheBoundIsRefused(t *testing.T) {
	defer func(m int) { maxDocument = m }(maxDocument)
	maxDocument = 64
	var r rec
	s := noEngine()
	msg := s.ImportCompose(context.Background(), demoFiles(), r.report())
	if !strings.Contains(msg, "larger than 64 bytes") {
		t.Fatalf("import refusal = %q", msg)
	}
	if len(r.imported) != 1 || r.imported[0] != "" || len(r.failed) != 1 || len(r.doneOut) != 0 {
		t.Fatalf("report: imported %q failed %q done %d", r.imported, r.failed, len(r.doneOut))
	}
	if s.imp.get() != "" {
		t.Fatalf("project %q after a refused preview", s.imp.get())
	}

	maxDocument = 1 << 20
	if msg := s.ImportCompose(context.Background(), demoFiles(), r.report()); msg != "" {
		t.Fatal(msg)
	}
	maxDocument = 64
	r = rec{}
	text, err := s.ExportCompose(context.Background(), "demo", r.report())
	if err == nil || text != "" || !strings.Contains(err.Error(), "larger than 64 bytes") || len(r.doneOut) != 0 {
		t.Fatalf("export: %q %v done %d", text, err, len(r.doneOut))
	}
}
