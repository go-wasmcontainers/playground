package session

// Hostile inputs to the compose import and export (PR #86 round 3): bombs are
// refused within a memory budget, names are refused with the held files kept,
// an export is the document or a refusal.

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/go-wasmcontainers/playground/internal/composefs"
)

// allocBudget is what one import of a hostile file may allocate in all
// (TotalAlloc, which is stricter than the peak). The largest legitimate input
// is 16 MiB.
const allocBudget = 512 << 20

// measured runs f and returns what it allocated and how long it took.
func measured(f func()) (uint64, time.Duration) {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	t := time.Now()
	f()
	d := time.Since(t)
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc, d
}

func one(name, data string) []composefs.File {
	return []composefs.File{{Name: name, Data: []byte(data)}}
}

func billionLaughs() string {
	var b strings.Builder
	b.WriteString("x-a0: &a0 [\"lol\",\"lol\",\"lol\",\"lol\",\"lol\",\"lol\",\"lol\",\"lol\",\"lol\"]\n")
	for i := 1; i <= 9; i++ {
		fmt.Fprintf(&b, "x-a%d: &a%d [", i, i)
		for j := 0; j < 9; j++ {
			if j > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, "*a%d", i-1)
		}
		b.WriteString("]\n")
	}
	b.WriteString("services:\n  web:\n    image: hello\n")
	return b.String()
}

func mergeBomb() string {
	var b strings.Builder
	b.WriteString("x-m0: &m0 {k0: v, k1: v, k2: v, k3: v, k4: v, k5: v, k6: v, k7: v}\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&b, "x-m%d: &m%d {a: {<<: *m%d}, b: {<<: *m%d}, c: {<<: *m%d}, d: {<<: *m%d}}\n", i, i, i-1, i-1, i-1, i-1)
	}
	b.WriteString("services:\n  web:\n    image: hello\n    labels: {<<: *m12}\n")
	return b.String()
}

func deepNesting() string {
	return "services:\n  web:\n    image: hello\n    x-deep: " + strings.Repeat("[", 100000) + strings.Repeat("]", 100000) + "\n"
}

// wideAlias: one long scalar, aliased many times where the schema takes a
// string. The node count stays small; the resolved document does not.
func wideAlias(strBytes, uses int) string {
	var b strings.Builder
	b.WriteString("name: demo\nservices:\n  web:\n    image: hello\n    command:\n      - &x \"")
	b.WriteString(strings.Repeat("A", strBytes))
	b.WriteString("\"\n")
	for i := 0; i < uses; i++ {
		b.WriteString("      - *x\n")
	}
	return b.String()
}

// R1: the classic bombs are refused, within the budget.
func TestReview86BombsAreRefused(t *testing.T) {
	for _, c := range []struct{ name, data string }{
		{"billion laughs", billionLaughs()},
		{"merge keys", mergeBomb()},
		{"deep nesting", deepNesting()},
	} {
		t.Run(c.name, func(t *testing.T) {
			var r rec
			s := noEngine()
			var msg string
			n, d := measured(func() { msg = s.ImportCompose(context.Background(), one("compose.yaml", c.data), r.report()) })
			t.Logf("%d input bytes, %d MiB allocated, %v: %.120q", len(c.data), n>>20, d, msg)
			if msg == "" {
				t.Errorf("accepted")
			}
			if n > allocBudget {
				t.Errorf("allocated %d MiB, budget %d MiB", n>>20, allocBudget>>20)
			}
			if d > 20*time.Second {
				t.Errorf("took %v", d)
			}
		})
	}
}

// R2: a long scalar aliased many times. The input is under 1 MiB.
func TestReview86WideAliasAmplification(t *testing.T) {
	// The Go runtime is held to 256 MiB for the test: a bomb that is not
	// refused cannot be satisfied from the host's whole memory.
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(256 << 20))
	for _, c := range []struct{ str, uses int }{{256 << 10, 200}, {512 << 10, 1000}} {
		data := wideAlias(c.str, c.uses)
		var r rec
		s := noEngine()
		var msg string
		var peak uint64
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			var m runtime.MemStats
			for {
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
					runtime.ReadMemStats(&m)
					if m.HeapInuse > peak {
						peak = m.HeapInuse
					}
				}
			}
		}()
		n, d := measured(func() { msg = s.ImportCompose(context.Background(), one("compose.yaml", data), r.report()) })
		close(stop)
		<-done
		preview := strings.Join(r.doneOut, "")
		t.Logf("string %d KiB x %d uses: %d input bytes, %d MiB allocated (x%d), peak heap in use %d MiB, %v: refusal %.120q; preview %d bytes, starts %.80q", c.str>>10, c.uses, len(data), n>>20, n/uint64(len(data)), peak>>20, d, msg, len(preview), preview)
		if msg == "" {
			t.Errorf("string %d KiB x %d: accepted (%d KiB of input expand to %d MiB)", c.str>>10, c.uses, len(data)>>10, (c.str*c.uses)>>20)
		}
		if len(r.failed) != 1 || len(r.doneOut) != 0 {
			t.Errorf("string %d KiB x %d: refusal reported %q, preview %d", c.str>>10, c.uses, r.failed, len(r.doneOut))
		}
		if n > 64<<20 {
			t.Errorf("string %d KiB x %d: allocated %d MiB from %d KiB of input, budget %d MiB", c.str>>10, c.uses, n>>20, len(data)>>10, allocBudget>>20)
		}
	}
}

// R3: interpolation: a .env value used many times.
func TestReview86InterpolationAmplification(t *testing.T) {
	env := "X=" + strings.Repeat("B", 900<<10) + "\n"
	var b strings.Builder
	b.WriteString("name: demo\nservices:\n  web:\n    image: hello\n    labels:\n")
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&b, "      l%d: \"${X}\"\n", i)
	}
	files := []composefs.File{{Name: ".env", Data: []byte(env)}, {Name: "compose.yaml", Data: []byte(b.String())}}
	var r rec
	s := noEngine()
	var msg string
	n, d := measured(func() { msg = s.ImportCompose(context.Background(), files, r.report()) })
	t.Logf("%d MiB allocated, %v: refusal %.120q", n>>20, d, msg)
	if n > allocBudget {
		t.Errorf("allocated %d MiB, budget %d MiB", n>>20, allocBudget>>20)
	}
}

// R4: include and extends cycles and fan-out end in a refusal.
func TestReview86IncludeExtendsCycles(t *testing.T) {
	cases := map[string][]composefs.File{
		"include self":  one("compose.yaml", "include:\n  - compose.yaml\nservices:\n  web:\n    image: hello\n"),
		"extends cycle": one("compose.yaml", "services:\n  a:\n    extends: {service: b}\n  b:\n    extends: {service: a}\n"),
		"include up":    one("compose.yaml", "include:\n  - ../../etc/passwd\nservices:\n  web:\n    image: hello\n"),
		"env_file up":   one("compose.yaml", "services:\n  web:\n    image: hello\n    env_file: ../../../etc/passwd\n"),
		"extends up":    one("compose.yaml", "services:\n  web:\n    extends: {file: /etc/passwd, service: x}\n"),
	}
	var fan []composefs.File
	for i := 0; i < 63; i++ {
		var b strings.Builder
		b.WriteString("include:\n")
		for j := 0; j < 63; j++ {
			if j != i {
				fmt.Fprintf(&b, "  - f%d.yaml\n", j)
			}
		}
		fmt.Fprintf(&b, "services:\n  s%d:\n    image: hello\n", i)
		fan = append(fan, composefs.File{Name: fmt.Sprintf("f%d.yaml", i), Data: []byte(b.String())})
	}
	fan = append(fan, composefs.File{Name: "compose.yaml", Data: []byte("include:\n  - f0.yaml\n  - f1.yaml\nservices:\n  web:\n    image: hello\n")})
	cases["include fan-out"] = fan
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			var r rec
			s := noEngine()
			var msg string
			n, d := measured(func() { msg = s.ImportCompose(context.Background(), files, r.report()) })
			t.Logf("%d MiB, %v: %.200q", n>>20, d, msg)
			if msg == "" {
				t.Errorf("accepted; preview %.300q", strings.Join(r.doneOut, ""))
			}
			if strings.Contains(msg, "root:") {
				t.Errorf("the host's passwd was read: %q", msg)
			}
			if n > allocBudget || d > 20*time.Second {
				t.Errorf("%d MiB in %v", n>>20, d)
			}
		})
	}
}

// R5: names that leave the directory, or are not a file name, are refused and
// the files already held are kept.
func TestReview86HostileNamesKeepTheHeldFiles(t *testing.T) {
	var r rec
	s := noEngine()
	if msg := s.ImportCompose(context.Background(), demoFiles(), r.report()); msg != "" {
		t.Fatal(msg)
	}
	for _, name := range []string{"", ".", "..", "../compose.yaml", "a/b.yaml", `a\b.yaml`, "/etc/passwd", ".git", ".envrc", "a\x00.yaml", "a\n.yaml", "a b.yaml", "<img src=x onerror=alert(1)>.yaml", "\u202egnp.yaml", strings.Repeat("a", 129), "é.yaml", "compose.yaml/"} {
		r = rec{}
		msg := s.ImportCompose(context.Background(), one(name, demoFile), r.report())
		if msg == "" {
			t.Errorf("name %q accepted", name)
		}
		if strings.ContainsAny(msg, "\x00\n\u202e") {
			t.Errorf("name %q: the refusal carries it raw: %q", name, msg)
		}
		if len(msg) > 400 {
			t.Errorf("name %q: refusal of %d bytes", name, len(msg))
		}
	}
	if got := s.ComposeFiles().Names(); len(got) != 1 || got[0] != "compose.yaml" {
		t.Fatalf("held files after refusals: %q", got)
	}
	if got := s.imp.get(); got != "demo" {
		t.Errorf("a refused import changed the project of the files still held: imp=%q, want %q", got, "demo")
	}
	// The files are still held, so is the export still served?
	r = rec{}
	if _, err := s.ExportCompose(context.Background(), "demo", r.report()); err != nil {
		t.Errorf("after a REFUSED import the held project can no longer be exported: %v", err)
	}
}

// R6: an export is the resolved document, whole, or a refusal: never part of it.
func TestReview86LargeExportIsWholeOrRefused(t *testing.T) {
	for _, services := range []int{10, 200} {
		var b strings.Builder
		b.WriteString("name: demo\nservices:\n")
		for i := 0; i < services; i++ {
			fmt.Fprintf(&b, "  s%04d:\n    image: hello\n    labels:\n      note: %q\n", i, strings.Repeat("n", 100*services))
		}
		var r rec
		s := noEngine()
		msg := s.ImportCompose(context.Background(), one("compose.yaml", b.String()), r.report())
		t.Logf("%d services, %d input bytes: import refusal %.160q, imported %q", services, b.Len(), msg, r.imported)
		text, err := s.ExportCompose(context.Background(), "demo", r.report())
		if err != nil {
			t.Logf("%d services: export refused: %.200v", services, err)
			if msg == "" {
				t.Errorf("%d services: imported without a refusal, yet not exportable: %.200v", services, err)
			}
			continue
		}
		var doc struct {
			Name     string
			Services map[string]any
		}
		if e := yaml.Unmarshal([]byte(text), &doc); e != nil {
			t.Errorf("%d services: the export (%d bytes) is not YAML: %v; it starts %.200q", services, len(text), e, text)
			continue
		}
		if len(doc.Services) != services {
			t.Errorf("%d services: the export (%d bytes) holds %d of them; it starts %.200q", services, len(text), len(doc.Services), text)
		}
	}
}

// R7: what the command prints beside the document (warnings) is not in the file.
func TestReview86ExportHasNoWarningText(t *testing.T) {
	var r rec
	s := noEngine()
	data := "name: demo\nservices:\n  web:\n    image: hello\n    environment:\n      A: \"${REVIEW86_UNSET}\"\n"
	if msg := s.ImportCompose(context.Background(), one("compose.yaml", data), r.report()); msg != "" {
		t.Fatalf("import: %s", msg)
	}
	text, err := s.ExportCompose(context.Background(), "demo", r.report())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("export:\n%s", text)
	var doc map[string]any
	if e := yaml.Unmarshal([]byte(text), &doc); e != nil {
		t.Errorf("the export is not YAML: %v", e)
	}
	// The round trip: the exported file, imported again.
	var r2 rec
	s2 := noEngine()
	msg2 := s2.ImportCompose(context.Background(), one("compose.yaml", text), r2.report())
	if msg2 != "" || s2.imp.get() != "demo" {
		t.Errorf("the exported file does not import again: refusal %.200q, project %q", msg2, s2.imp.get())
	}
	if strings.Contains(strings.ToLower(text), "warn") || strings.Contains(text, "not set") {
		t.Errorf("the export carries the command's warning text")
	}
}

// R8: the process environment does not reach the export (natively the CLI
// reads os.Environ; the page has none, so this is what a native embedder gets).
func TestReview86ExportAndTheEnvironment(t *testing.T) {
	t.Setenv("REVIEW86_SECRET", "s3cr3t-from-the-host")
	var r rec
	s := noEngine()
	data := "name: demo\nservices:\n  web:\n    image: hello\n    environment:\n      A: \"${REVIEW86_SECRET}\"\n"
	s.ImportCompose(context.Background(), one("compose.yaml", data), r.report())
	text, _ := s.ExportCompose(context.Background(), "demo", r.report())
	if strings.Contains(text, "s3cr3t-from-the-host") {
		t.Logf("NOTE (native only): the export interpolates the PROCESS environment; a js/wasm page has an empty one")
	}
}

// R9: the project the import reports is the document's own name.
func TestReview86ProjectSpoofing(t *testing.T) {
	for _, data := range []string{
		"services:\n  web:\n    image: hello\n    labels:\n      a: |\n        x\n        name: evil\n",
		"x-a: \"\\nname: evil\"\nservices:\n  web:\n    image: hello\n",
		"name: real\nservices:\n  web:\n    image: hello\n    command: [\"\\nname: evil\\n\"]\n",
		"name: \"real\"\nx-z: 'name: evil'\nservices:\n  web:\n    image: \"${U:-hello}\\nname: evil\"\n",
	} {
		var r rec
		s := noEngine()
		msg := s.ImportCompose(context.Background(), one("compose.yaml", data), r.report())
		if msg != "" {
			t.Logf("refused: %.120q", msg)
			continue
		}
		var doc struct{ Name string }
		if e := yaml.Unmarshal([]byte(r.doneOut[0]), &doc); e != nil {
			t.Errorf("preview not YAML: %v", e)
			continue
		}
		if got := s.imp.get(); got != doc.Name && got != "" {
			t.Errorf("imported project %q, the document's is %q\n%s", got, doc.Name, r.doneOut[0])
		}
	}
}

func FuzzProjectOf(f *testing.F) {
	for _, s := range []string{"name: demo\n", "name: \"a\"\n", "name:", "x\nname: 'b'", "name: A B", " name: x", "name: " + strings.Repeat("a", 65), "name:\t-x", "name: a\r\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		p := projectOf(s)
		if p != "" && !projectName.MatchString(p) {
			t.Fatalf("projectOf(%q) = %q, not a project name", s, p)
		}
		if strings.ContainsAny(p, " ;|&$`'\"\\\n\r\t<>") {
			t.Fatalf("projectOf(%q) = %q reaches a shell line", s, p)
		}
	})
}

func FuzzImportExportCompose(f *testing.F) {
	f.Add("compose.yaml", demoFile, "", "demo")
	f.Add("compose.yaml", "services: [", "X=1\n", "demo")
	f.Add("../x", demoFile, "", "a b; rm")
	f.Add("compose.yaml", "name: n\nservices:\n  a:\n    image: ${X}\n    labels: {<<: {a: b}}\n", "X=y\n", "n")
	f.Add("compose.json", `{"name":"j","services":{"a":{"image":"hello"}}}`, "", "j")
	f.Add("compose.hcl", "name = \"h\"\nservice \"a\" {\n  image = \"hello\"\n}\n", "", "h")
	f.Add("compose.yaml", "x: &a [*a]\n", "", "")
	f.Add("compose.yaml", "include: [compose.yaml]\n", "", "")
	f.Fuzz(func(t *testing.T, name, data, env, project string) {
		if len(data) > 64<<10 || len(env) > 64<<10 {
			t.Skip()
		}
		var r rec
		s := noEngine()
		files := []composefs.File{{Name: name, Data: []byte(data)}}
		if env != "" {
			files = append(files, composefs.File{Name: ".env", Data: []byte(env)})
		}
		msg := s.ImportCompose(context.Background(), files, r.report())
		imp := s.imp.get()
		if imp != "" && !projectName.MatchString(imp) {
			t.Fatalf("imported project %q is not a name", imp)
		}
		if msg != "" {
			if len(r.failed) == 0 {
				t.Fatalf("a refusal was not reported: %q", msg)
			}
			if imp != "" {
				t.Fatalf("a refused import left the project %q", imp)
			}
			if len(r.doneArgs) != 0 {
				t.Fatalf("a refused import reported a command: %q", r.doneArgs)
			}
		}
		for _, p := range []string{project, imp} {
			r = rec{}
			text, err := s.ExportCompose(context.Background(), p, r.report())
			if err != nil {
				if text != "" || len(r.failed) != 1 || len(r.doneArgs) != 0 {
					t.Fatalf("a refused export: text %q failed %q done %q", text, r.failed, r.doneArgs)
				}
				continue
			}
			if p != imp || imp == "" {
				t.Fatalf("project %q exported, the imported one is %q", p, imp)
			}
			var doc struct{ Name string }
			if e := yaml.Unmarshal([]byte(text), &doc); e != nil {
				t.Fatalf("the export is not YAML: %v\ninput %q\nexport %q", e, data, text)
			}
			if doc.Name != p {
				t.Fatalf("the export names %q, asked for %q\ninput %q\nexport %q", doc.Name, p, data, text)
			}
		}
	})
}
