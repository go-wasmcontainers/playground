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
//
// Each callback must return promptly and must not block waiting on something
// that may not come: reports are delivered one at a time, in order, so one that
// never returns holds up every later report, those of a newer import included.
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

	// Reports are delivered one at a time, in the order the operations queued
	// them (qmu guards queue and draining): whoever finds no delivery under way
	// becomes the deliverer, and an operation that finds one (another goroutine,
	// or a report that re-entered the session) only queues its reports and
	// returns. A report is never made after a later one, and the generation is
	// checked at the instant of delivery, which only the deliverer reaches.
	qmu      sync.Mutex
	queue    []queuedReport
	draining bool
}

// queuedReport is one report; a guarded one is dropped when an import later
// than gen has been accepted.
type queuedReport struct {
	f       func()
	gen     uint64
	guarded bool
}

// deliver queues calls and, if no delivery is under way, becomes the deliverer.
//
// Contract for a report: it must RETURN, and promptly. Reports are delivered by
// one goroutine, in order, and that order is what keeps the view from hearing a
// stale report last, so a report that blocks holds up every report queued
// behind it, including those of a newer import. Nothing bounds a report: a
// timeout would have to abandon a report that is still running, and the view
// could then hear it AFTER a later one, which is the very thing the single
// deliverer prevents. (A report may panic or call runtime.Goexit; see below.)
func (p *importedProject) deliver(calls reportCalls) {
	p.qmu.Lock()
	p.queue = append(p.queue, calls...)
	if p.draining {
		p.qmu.Unlock()
		return
	}
	p.draining = true
	p.qmu.Unlock()
	// A report that panics must neither leave delivery stuck nor strand the
	// reports queued behind it: each runs on its own, the rest are still made,
	// and the first panic is raised again, in this goroutine, once the queue is
	// empty.
	var st drainState
	defer func() {
		if st.didPanic {
			panic(st.panicked)
		}
	}()
	p.drain(&st)
}

// drainState remembers the first panic of a delivery.
type drainState struct {
	panicked any
	didPanic bool
}

// drain makes the queued reports until the queue is empty, then ends the
// delivery (draining = false). A report that calls runtime.Goexit is not a
// panic, so recover does not see it and the goroutine unwinds through here: the
// deferred call below then drains what is left (qmu is not held while a report
// runs) before the goroutine ends, so the reports queued behind it are made, in
// order, and delivery is reset on every exit path.
func (p *importedProject) drain(st *drainState) {
	finished := false
	defer func() {
		if !finished {
			p.drain(st)
		}
	}()
	run := func(f func()) {
		defer func() {
			if r := recover(); r != nil && !st.didPanic {
				st.panicked, st.didPanic = r, true
			}
		}()
		f()
	}
	p.qmu.Lock()
	for len(p.queue) > 0 {
		q := p.queue[0]
		p.queue[0] = queuedReport{}
		p.queue = p.queue[1:]
		p.qmu.Unlock()
		if !q.guarded || p.current(q.gen) {
			run(q.f)
		}
		p.qmu.Lock()
	}
	p.draining = false
	p.qmu.Unlock()
	finished = true
}

func (p *importedProject) next() uint64 { p.mu.Lock(); defer p.mu.Unlock(); p.gen++; return p.gen }
func (p *importedProject) cur() uint64  { p.mu.Lock(); defer p.mu.Unlock(); return p.gen }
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
	s.imp.deliver(calls)
	return msg
}

// afterImportUnlock is a test seam: called between an import's release of the
// lock and its first report, where a descheduled goroutine would wait.
var afterImportUnlock func()

// afterExportUnlock is the same seam for an export.
var afterExportUnlock func()

// reportCalls are the reports an operation decided on while it held the lock,
// in order; they are made once it has released it.
type reportCalls []queuedReport

func (c *reportCalls) add(f func()) { *c = append(*c, queuedReport{f: f}) }

// addGuarded queues a report dropped once an import later than gen is accepted.
func (c *reportCalls) addGuarded(gen uint64, f func()) {
	*c = append(*c, queuedReport{f: f, gen: gen, guarded: true})
}

func (s *Session) importLocked(ctx context.Context, files []composefs.File, rep ComposeReport) (string, reportCalls) {
	var calls reportCalls
	s.imp.op.Lock()
	defer s.imp.op.Unlock()
	if err := s.ComposeFiles().Import(files); err != nil {
		// Refused before a byte was kept: the files held, and the project they
		// were imported as, are as they were, so the generation does not move
		// and the reports of the import that holds them stand.
		msg := err.Error()
		calls.add(func() { rep.failed(msg) })
		return msg, calls
	}
	// The import is accepted: it overtakes the earlier ones, whose reports not
	// yet made are dropped; add queues this one's reports likewise.
	gen := s.imp.next()
	add := func(f func()) { calls.addGuarded(gen, f) }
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
	if afterExportUnlock != nil {
		afterExportUnlock()
	}
	s.imp.deliver(calls)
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
	// The document is of the project imported by the generation read here, under
	// op: once a later import is accepted it is stale and is not reported.
	calls.addGuarded(s.imp.cur(), func() { rep.done(args, doc) })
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
