package composefs

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func wide(strBytes, uses int) string {
	var b strings.Builder
	b.WriteString("services:\n  web:\n    command:\n      - &x \"")
	b.WriteString(strings.Repeat("A", strBytes))
	b.WriteString("\"\n")
	for i := 0; i < uses; i++ {
		b.WriteString("      - *x\n")
	}
	return b.String()
}

// check is CheckExpansion with a watchdog: a walk of the expansion instead of
// its computation fails the test by assertion, it does not run to the suite's
// timeout.
func check(t *testing.T, files []File) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- CheckExpansion(files) }()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the expansion is being walked, not computed")
		return nil
	}
}

func TestCheckExpansion(t *testing.T) {
	laughs := "a0: &a0 [lol, lol, lol, lol, lol, lol, lol, lol, lol]\n"
	for i := 1; i <= 9; i++ {
		laughs += fmt.Sprintf("a%d: &a%d [*a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d]\n", i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
	}
	for _, c := range []struct {
		name  string
		files []File
		bad   bool
	}{
		{"plain", []File{{Name: "c.yaml", Data: []byte("services:\n  a:\n    image: hello\n")}}, false},
		{"wide alias over", []File{{Name: "c.yaml", Data: []byte(wide(512<<10, 1000))}}, true},
		{"wide alias just under", []File{{Name: "c.yaml", Data: []byte(wide(1<<20, 14))}}, false},
		{"just over", []File{{Name: "c.yaml", Data: []byte(wide(1<<20, 17))}}, true},
		{"billion laughs", []File{{Name: "c.yaml", Data: []byte(laughs)}}, true},
		{"cycle", []File{{Name: "c.yaml", Data: []byte("a: &a [*a]\n")}}, true},
		{"json", []File{{Name: "c.json", Data: []byte(`{"a":"x"}`)}}, false},
		{"not yaml is the loader's", []File{{Name: "c.yaml", Data: []byte("services: [")}}, false},
		{".env is no yaml", []File{{Name: ".env", Data: []byte("X=&a *a\n")}}, false},
		{"summed over files", []File{{Name: "a.yaml", Data: []byte(wide(1<<20, 9))}, {Name: "b.yaml", Data: []byte(wide(1<<20, 9))}}, true},
	} {
		err := check(t, c.files)
		if (err != nil) != c.bad || (err != nil && !errors.Is(err, ErrExpansion)) {
			t.Errorf("%s: err = %v, want refusal=%v", c.name, err, c.bad)
		}
	}
}

// The bound is on the scalar bytes: exactly MaxExpandedBytes is accepted, one
// more is refused, within a file and across files.
func TestCheckExpansionBoundary(t *testing.T) {
	scalar := func(n int) []byte { return []byte(strings.Repeat("A", n)) }
	if err := CheckExpansion([]File{{Name: "a.yaml", Data: scalar(MaxExpandedBytes)}}); err != nil {
		t.Errorf("exactly the bound, one file: %v", err)
	}
	if err := CheckExpansion([]File{{Name: "a.yaml", Data: scalar(MaxExpandedBytes + 1)}}); err == nil {
		t.Error("one over the bound, one file: accepted")
	}
	half := MaxExpandedBytes / 2
	if err := CheckExpansion([]File{{Name: "a.yaml", Data: scalar(half)}, {Name: "b.yaml", Data: scalar(half)}}); err != nil {
		t.Errorf("exactly the bound, two files: %v", err)
	}
	if err := CheckExpansion([]File{{Name: "a.yaml", Data: scalar(half)}, {Name: "b.yaml", Data: scalar(half + 1)}}); err == nil {
		t.Error("one over the bound, two files: accepted")
	}
	if got := add(sat, sat); got != sat {
		t.Errorf("add saturates at %d, got %d", sat, got)
	}
}

// The size of a node is computed once: 40 levels of nine aliases each would
// take 9^40 steps without it. A hang is reported as a failure.
func TestCheckExpansionIsLinear(t *testing.T) {
	var b strings.Builder
	b.WriteString("a0: &a0 [lol]\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b, "a%d: &a%d [*a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d, *a%d]\n", i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
	}
	if err := check(t, []File{{Name: "c.yaml", Data: []byte(b.String())}}); !errors.Is(err, ErrExpansion) {
		t.Fatalf("err = %v", err)
	}
}

// The refusal keeps what the store held.
func TestImportRefusesExpansionAndKeepsFiles(t *testing.T) {
	var s Store
	if err := s.Import([]File{{Name: "keep.yaml", Data: []byte("a: b\n")}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Import([]File{{Name: "bomb.yaml", Data: []byte(wide(512<<10, 1000))}}); err == nil {
		t.Fatal("bomb accepted")
	}
	if got := s.Names(); len(got) != 1 || got[0] != "keep.yaml" {
		t.Fatalf("held %q", got)
	}
}

func FuzzCheckExpansion(f *testing.F) {
	f.Add("a: &a [x]\nb: *a\n")
	f.Add("a: &a [*a]\n")
	f.Add("a0: &a [x,x]\na1: &b [*a,*a]\na2: &c [*b,*b]\n")
	f.Add("<<: *x\n")
	f.Add("---\na\n---\nb\n")
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 64<<10 {
			t.Skip()
		}
		_ = CheckExpansion([]File{{Name: "c.yaml", Data: []byte(s)}})
	})
}
