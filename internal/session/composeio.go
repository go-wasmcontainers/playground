package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/go-wasmcontainers/playground/internal/composefs"
)

// projectName is what a compose project may be called when the page asks for
// its export: the name reaches a shell line, so nothing else gets through.
var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ComposeReport is where the outcome of a compose import or export goes (the
// dashboard's Topology viewmodel, on the page). Every field may be nil.
type ComposeReport struct {
	// Imported names the project the current import loaded ("" when the files
	// name none or do not load).
	Imported func(project string)
	// Failed shows a refusal or an error.
	Failed func(msg string)
	// Done reports a wctr command that really ran, with its output.
	Done func(args []string, output string)
}

func (r ComposeReport) imported(p string) {
	if r.Imported != nil {
		r.Imported(p)
	}
}

func (r ComposeReport) failed(m string) {
	if r.Failed != nil {
		r.Failed(m)
	}
}

func (r ComposeReport) done(a []string, o string) {
	if r.Done != nil {
		r.Done(a, o)
	}
}

// importedProject is the project of the last successful import, which is the
// only one ExportCompose serves.
type importedProject struct {
	// op serialises whole imports and exports: an import is its store write,
	// its preview and its project, and two of them interleaved could leave the
	// project of one over the files of the other.
	op   sync.Mutex
	mu   sync.Mutex
	name string
	// gen counts imports, taken under op: an import's reports run after op is
	// released, and one that a later import has overtaken is dropped, so the
	// view is never told about the older project last.
	gen uint64
}

func (p *importedProject) next() uint64 { p.mu.Lock(); defer p.mu.Unlock(); p.gen++; return p.gen }
func (p *importedProject) current(g uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gen == g
}

// maxDocument is the most a `compose config` document may be, as the import
// preview and as the export: larger is refused, never cut.
var maxDocument = composefs.MaxExpandedBytes

// capWriter keeps what is written to it up to max bytes and notes any excess.
type capWriter struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.over || c.buf.Len()+len(p) > c.max {
		c.over = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

// config runs `wctr <args>` with standard output and standard error apart: the
// document is standard output alone, kept whole or reported as over the bound,
// with no terminal rate limit in between.
func (s *Session) config(ctx context.Context, args []string) (doc string, errText string, ok bool, over bool) {
	stdout, stderr := &capWriter{max: maxDocument}, &capWriter{max: 4 << 10}
	r := s.wctr(ctx, args, strings.NewReader(""), stdout, stderr)
	errText = tidy(stderr.buf.String())
	if errText == "" && r.Code != 0 {
		errText = tidy(stdout.buf.String())
	}
	return stdout.buf.String(), errText, r.Code == 0, stdout.over
}

// tidy makes a command's own words fit a one-line status: no control
// characters, at most 400 bytes.
func tidy(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '‮' {
			return -1
		}
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
	if len(s) > 400 {
		s = strings.ToValidUTF8(s[:400], "") + "..."
	}
	return s
}

func (p *importedProject) set(n string) { p.mu.Lock(); p.name = n; p.mu.Unlock() }
func (p *importedProject) get() string  { p.mu.Lock(); defer p.mu.Unlock(); return p.name }

// HasCompose reports whether the session holds imported compose files: a new
// import would replace them.
func (s *Session) HasCompose() bool { return len(s.ComposeFiles().Names()) > 0 }

// ImportCompose keeps files as the session's compose set, runs
// `wctr compose config` over them as a preview, and reports the project and
// the preview. It returns "" or the refusal (also reported through Failed).
func (s *Session) ImportCompose(ctx context.Context, files []composefs.File, rep ComposeReport) string {
	msg, calls := s.importLocked(ctx, files, rep)
	if afterImportUnlock != nil {
		afterImportUnlock()
	}
	// The reports run with the lock released: a report that re-enters the
	// session (or blocks) cannot deadlock an import or an export. Each is
	// dropped if a later import has overtaken this one (see importedProject.gen);
	// a report already under way is not recalled.
	calls.run()
	return msg
}

// afterImportUnlock is a test seam: called between an import's release of the
// lock and its first report, where a descheduled goroutine would wait.
var afterImportUnlock func()

// reportCalls are the reports an operation decided on while it held the lock,
// in order; they are made once it has released it.
type reportCalls []func()

func (c *reportCalls) add(f func()) { *c = append(*c, f) }

func (c reportCalls) run() {
	for _, f := range c {
		f()
	}
}

func (s *Session) importLocked(ctx context.Context, files []composefs.File, rep ComposeReport) (string, reportCalls) {
	var calls reportCalls
	s.imp.op.Lock()
	defer s.imp.op.Unlock()
	gen := s.imp.next()
	// add queues a report that is dropped when a later import has overtaken
	// this one by the time it would be made.
	add := func(f func()) {
		calls.add(func() {
			if s.imp.current(gen) {
				f()
			}
		})
	}
	if err := s.ComposeFiles().Import(files); err != nil {
		// Refused before a byte was kept: the files held, and the project they
		// were imported as, are as they were.
		msg := err.Error()
		add(func() { rep.failed(msg) })
		return msg, calls
	}
	// From here the store holds the new files: until their preview succeeds no
	// project is imported.
	s.imp.set("")
	args := []string{"compose", "config"}
	doc, errText, ok, over := s.config(ctx, args)
	if !ok || over {
		msg := "import: compose config: " + errText
		if over {
			msg = fmt.Sprintf("import: the resolved document is larger than %d bytes", maxDocument)
		}
		add(func() { rep.imported("") })
		add(func() { rep.failed(msg) })
		return msg, calls
	}
	project := projectOf(doc)
	s.imp.set(project)
	add(func() { rep.imported(project) })
	add(func() { rep.done(args, doc) })
	return "", calls
}

// ExportCompose returns the resolved compose text of the imported project. It
// is refused, and the refusal reported, for any other project, for a name that
// is not one, and when the store no longer holds the imported files.
func (s *Session) ExportCompose(ctx context.Context, project string, rep ComposeReport) (string, error) {
	doc, calls, err := s.exportLocked(ctx, project, rep)
	// With the lock released, as in ImportCompose.
	calls.run()
	return doc, err
}

func (s *Session) exportLocked(ctx context.Context, project string, rep ComposeReport) (string, reportCalls, error) {
	var calls reportCalls
	fail := func(msg string) (string, reportCalls, error) {
		calls.add(func() { rep.failed(msg) })
		return "", calls, errors.New(msg)
	}
	if !projectName.MatchString(project) {
		return fail("export: not a project name")
	}
	s.imp.op.Lock()
	defer s.imp.op.Unlock()
	if !s.HasCompose() {
		return fail("export: the imported files are no longer held; import them again")
	}
	if imp := s.imp.get(); imp == "" || imp != project {
		return fail("export: only the imported project can be exported")
	}
	args := []string{"compose", "-p", project, "config"}
	doc, errText, ok, over := s.config(ctx, args)
	if over {
		return fail(fmt.Sprintf("export: the resolved document is larger than %d bytes", maxDocument))
	}
	if !ok || doc == "" {
		return fail("export: " + errText)
	}
	calls.add(func() { rep.done(args, doc) })
	return doc, calls, nil
}

// projectOf reads the top-level `name:` of a resolved compose document.
func projectOf(config string) string {
	for _, l := range strings.Split(config, "\n") {
		if v, ok := strings.CutPrefix(l, "name:"); ok {
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			if projectName.MatchString(v) {
				return v
			}
			return ""
		}
	}
	return ""
}
