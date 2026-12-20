//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-wasmcontainers/playground/internal/site"
	"github.com/mxschmitt/playwright-go"
)

// Where does lost output go? The soak's lost-output number is the page's clock
// against the frames the worklet rendered: it cannot tell a process() that ran
// long (our mixer's block paint) from an audio thread the OS did not schedule at
// all. This probe records it on the audio thread itself.
//
// A wrapper placed in front of audioring's worklet script (see probeRoute) wraps
// registerProcessor: the registered class becomes a subclass whose process()
// reads Date.now() (performance.now may be missing in that scope; a 1 ms step is
// enough for losses of 10 ms and more) before and after the real process(), and
// keeps in a bounded SharedArrayBuffer only the calls that took 10 ms or more
// and the calls that came 10 ms or more (plus one render quantum) after the
// previous one ended. Nothing of audioring or of the page's sound path changes
// but one option in web/audio.js that hands the buffer to the node when the test
// set window.__wctrAudioProbe.
//
// Buffer (Float64Array): [0] records kept, [1] overflow flag, [2] a busy-wait to
// plant in the next process() call (ms; the verification test's fault), [3]
// calls made, [4] end of the last call, [5] start of the last call (greater than
// [4] while a call is running), then from [8] triples (start, end, previous end).
const (
	probeRecords  = 2048
	probeHeader   = 8
	probeSlowMs   = 10.0 // a call this long, or a gap this far past one quantum, is kept
	probeModuleJS = `;(() => {
const N = %d, HDR = %d;
const reg = globalThis.registerProcessor;
globalThis.registerProcessor = (name, cls) => {
  class Probed extends cls {
    constructor(options) {
      super(options);
      const sab = options && options.processorOptions && options.processorOptions.probe;
      this.__probe = sab ? new Float64Array(sab) : null;
      this.__prevEnd = 0;
    }
    process(inputs, outputs, parameters) {
      const p = this.__probe;
      if (!p) return super.process(inputs, outputs, parameters);
      const t0 = Date.now();
      p[5] = t0;
      const busy = p[2];
      if (busy > 0) { p[2] = 0; while (Date.now() - t0 < busy) {} }
      const r = super.process(inputs, outputs, parameters);
      const t1 = Date.now();
      p[4] = t1;
      p[3] += 1;
      const prev = this.__prevEnd;
      if (t1 - t0 >= %g || (prev && t0 - prev >= %g + 128000 / sampleRate)) {
        const n = p[0];
        if (n >= N) p[1] = 1;
        else { const k = HDR + 3 * n; p[k] = t0; p[k + 1] = t1; p[k + 2] = prev; p[0] = n + 1; }
      }
      this.__prevEnd = t1;
      return r;
    }
  }
  reg(name, Probed);
};
})();
`
)

// probeSetupJS sets window.__wctrAudioProbe: the buffer the page hands
// to the node.
func probeSetupJS() string {
	return fmt.Sprintf(`window.__wctrAudioProbe = (() => {
  const sab = new SharedArrayBuffer(8 * (%d + 3 * %d));
  return { sab, f64: new Float64Array(sab) };
})();`, probeHeader, probeRecords)
}

// probeRoute serves the site with the probe's wrapper in front of the worklet
// script, and returns its URL. The page's CSP (script-src 'self') refuses a blob
// module, and a worklet's script request is not seen by the browser's routes, so
// the wrapper rides in the one script the page loads for the worklet; the file on
// disk is not touched.
func probeRoute(t *testing.T) string {
	prelude := fmt.Sprintf(probeModuleJS, probeRecords, probeHeader, probeSlowMs, probeSlowMs)
	inner := site.Handler(siteDir, "/playground", true)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/audio-worklet.js") {
			inner.ServeHTTP(w, r)
			return
		}
		r.Header.Del("If-None-Match")
		r.Header.Del("If-Modified-Since")
		rec := httptest.NewRecorder()
		inner.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			if k != "Content-Length" && k != "Etag" && k != "Last-Modified" {
				w.Header()[k] = v
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(rec.Code)
		w.Write([]byte(prelude))
		w.Write(rec.Body.Bytes())
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return "http://" + l.Addr().String() + "/playground/"
}

// probeRec is one kept call: its start and end and the end of the call before
// (0 when the call before was not kept), in epoch ms.
type probeRec struct{ Start, End, PrevEnd float64 }

// probeRead is what the buffer holds.
type probeRead struct {
	Calls     float64 // process() calls made
	Overflow  bool    // records were dropped
	LastStart float64
	LastEnd   float64
	Recs      []probeRec
}

const probeReadJS = `() => {
  const pr = window.__wctrAudioProbe;
  if (!pr) return null;
  const p = pr.f64, n = p[0];
  return { calls: p[3], overflow: p[1] !== 0, lastEnd: p[4], lastStart: p[5], recs: Array.from(p.subarray(8, 8 + 3 * n)) };
}`

// readProbe reads the buffer through eval (the page's Evaluate).
func readProbe(eval func(js string) (any, error)) (probeRead, error) {
	v, err := eval(probeReadJS)
	if err != nil {
		return probeRead{}, err
	}
	if v == nil {
		return probeRead{}, fmt.Errorf("the page has no probe")
	}
	raw, _ := json.Marshal(v)
	var j struct {
		Calls     float64   `json:"calls"`
		Overflow  bool      `json:"overflow"`
		LastEnd   float64   `json:"lastEnd"`
		LastStart float64   `json:"lastStart"`
		Recs      []float64 `json:"recs"`
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		return probeRead{}, err
	}
	if len(j.Recs)%3 != 0 {
		return probeRead{}, fmt.Errorf("a record buffer of %d numbers", len(j.Recs))
	}
	rd := probeRead{Calls: j.Calls, Overflow: j.Overflow, LastEnd: j.LastEnd, LastStart: j.LastStart}
	for i := 0; i < len(j.Recs); i += 3 {
		rd.Recs = append(rd.Recs, probeRec{j.Recs[i], j.Recs[i+1], j.Recs[i+2]})
	}
	return rd, nil
}

// probeLoss is what the record says about [from, to] (epoch ms): the time lost
// inside our process() calls and the time the thread did not call us at all
// (each gap less the one render quantum a healthy gap holds), with the epoch ms
// of the worst event of each kind.
type probeLoss struct {
	InsideMs, BetweenMs float64
	InsideAt, BetweenAt float64
	Calls               int
}

// probeLossOf reads a record for the window. A buffer that saw no call, or that
// dropped records, is an error: a missing record is not time between calls.
// quantumMs is one render quantum (128 frames) at the context's rate.
func probeLossOf(rd probeRead, from, to, quantumMs float64) (probeLoss, error) {
	var l probeLoss
	if rd.Calls <= 0 {
		return l, fmt.Errorf("process() was never called while the probe was loaded")
	}
	if rd.Overflow {
		return l, fmt.Errorf("the record overflowed (%d kept)", len(rd.Recs))
	}
	clip := func(a, b float64) float64 { return max(0, min(b, to)-max(a, from)) }
	var worstIn, worstBt float64
	for _, r := range rd.Recs {
		if r.End-r.Start >= probeSlowMs {
			if d := clip(r.Start, r.End); d > 0 {
				l.InsideMs += d
				if d > worstIn {
					worstIn, l.InsideAt = d, max(r.Start, from)
				}
			}
		}
		if r.PrevEnd > 0 && r.Start-r.PrevEnd >= probeSlowMs+quantumMs {
			if d := max(0, clip(r.PrevEnd, r.Start)-quantumMs); d > 0 {
				l.BetweenMs += d
				if d > worstBt {
					worstBt, l.BetweenAt = d, max(r.PrevEnd, from)
				}
			}
		}
	}
	// What the records cannot hold: the last call has not come back, or no call
	// has been made since. A call still running at the end is inside, never between.
	if rd.LastStart > rd.LastEnd {
		if d := clip(rd.LastStart, to); d >= probeSlowMs {
			l.InsideMs += d
			if d > worstIn {
				l.InsideAt = max(rd.LastStart, from)
			}
		}
	} else if gap := to - max(rd.LastEnd, from); gap >= probeSlowMs+quantumMs {
		d := gap - quantumMs
		l.BetweenMs += d
		if d > worstBt {
			l.BetweenAt = max(rd.LastEnd, from)
		}
	}
	l.Calls = int(rd.Calls)
	return l, nil
}

// clockAt prints an epoch in ms as a local clock time.
func clockAt(ms float64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(int64(ms)).Format("15:04:05.000")
}

// soakOutcome is a run's verdict on lost output: pass, fail, or inconclusive (more
// than the bound lost in all, none of it inside our process(): the audio thread
// was not scheduled, and the run says nothing about our code either way).
type soakOutcome int

const (
	outcomePass soakOutcome = iota
	outcomeInconclusive
	outcomeFail
)

func (o soakOutcome) String() string {
	return [...]string{"pass", "inconclusive", "fail"}[o]
}

// maxProbeRuns is how many fresh-page runs one test makes to get a complete
// measurement.
const maxProbeRuns = 3

// measureUntilConclusive makes up to max runs (numbered from 1), each on a fresh
// page, and stops at the first that is not inconclusive. A pass or a failure is
// final; max inconclusive runs in a row are inconclusive.
func measureUntilConclusive(max int, run func(n int) soakOutcome) soakOutcome {
	last := outcomeInconclusive
	for n := 1; n <= max; n++ {
		if last = run(n); last != outcomeInconclusive {
			return last
		}
	}
	return last
}

// runUntilConclusive runs body as subtests run1.. (each starts its own browser),
// by measureUntilConclusive's rule; a failed subtest is final, and maxProbeRuns
// inconclusive ones fail t.
func runUntilConclusive(t *testing.T, body func(t *testing.T) soakOutcome) {
	t.Helper()
	final := measureUntilConclusive(maxProbeRuns, func(n int) soakOutcome {
		out := outcomeFail
		if !t.Run(fmt.Sprintf("run%d", n), func(t *testing.T) { out = body(t) }) {
			return outcomeFail
		}
		return out
	})
	if final == outcomeInconclusive {
		t.Error(notScheduledMsg(maxProbeRuns))
	}
}

// notScheduledMsg is the failure of max inconclusive runs.
func notScheduledMsg(runs int) string {
	return fmt.Sprintf("%d runs on a fresh page each lost more than %.0f ms of output with no more than %.0f ms of it inside process(): the sound thread was not scheduled (the host did not run it), so the lane cannot say whether the mixer keeps pace", runs, lostOutputBoundMs, lostOutputBoundMs)
}

// probeLine is the part of the SOUND line that answers where the time went.
func probeLine(r soakResult) string {
	if !r.ProbeWanted {
		return ""
	}
	if !r.ProbeOK {
		return fmt.Sprintf(", probe: no record (%s)", r.ProbeNote)
	}
	return fmt.Sprintf(", probe: lost inside process() %.1f ms (worst at %s), between calls %.1f ms (worst at %s), %d calls",
		r.InsideMs, clockAt(r.InsideAt), r.BetweenMs, clockAt(r.BetweenAt), r.ProbeCalls)
}

// Verify the instrument in a real worklet: a 150 ms busy loop planted in
// process() must show as inside our call, and a context suspended for 250 ms as
// time between calls. A correctness test of the instrument, not a timing
// measurement: the thresholds are far from what load moves.
func TestAudioProbeSeesWhereTimeIsLost(t *testing.T) {
	if os.Getenv("E2E_URL") != "" {
		t.Skip("builds its own site")
	}
	pw, err := playwright.Run()
	if err != nil {
		t.Fatal(err)
	}
	defer pw.Stop()
	browser := newAudioBrowser(t, pw)
	defer browser.Close()
	a := freshTab(t, browser, probeRoute(t), "chromium/probe")
	a.eval("() => { " + probeSetupJS() + " return true; }")
	if n := a.openVoices(1, voicesCtlBytes, voicesMixRate, true, false, false); n != 1 {
		t.Fatalf("the voices stream: %d streams held, want 1", n)
	}
	a.click()
	a.until("the AudioContext did not run", `() => window.__wctrAudio.state() === "running"`, 5*time.Second)
	a.until("the voices node did not attach", `() => window.__wctrAudio.stats().some((s) => s.attached && s.voices)`, 30*time.Second)
	a.until("the mixer painted nothing", `() => window.__wctrAudio.stats().some((s) => s.painted > 0)`, 15*time.Second)
	instrumentCheck(t, a.eval, 128000/a.contextRate())
}

// instrumentCheck plants the two faults in a page that plays through the probe
// (eval runs JS in it, failing the test on an error) and checks each is read where
// it was planted. Shared by the Chromium and the Firefox checks.
func instrumentCheck(t *testing.T, ev func(js string) any, quantum float64) {
	t.Helper()
	eval := func(js string) (any, error) { return ev(js), nil }
	window := func(what string, fault func()) probeLoss {
		time.Sleep(time.Second)
		from := float64(time.Now().UnixMilli())
		fault()
		time.Sleep(time.Second)
		rd, err := readProbe(eval)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		l, err := probeLossOf(rd, from, float64(time.Now().UnixMilli()), quantum)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		t.Logf("%s: inside %.0f ms at %s, between %.0f ms at %s, %d calls", what, l.InsideMs, clockAt(l.InsideAt), l.BetweenMs, clockAt(l.BetweenAt), l.Calls)
		return l
	}
	// Nothing planted: nothing to see.
	if l := window("quiet", func() {}); l.InsideMs > 50 || l.BetweenMs > 50 {
		t.Errorf("a quiet second shows %.0f ms inside and %.0f between", l.InsideMs, l.BetweenMs)
	}
	busy := window("planted 150 ms busy loop in process()", func() {
		ev(`() => { window.__wctrAudioProbe.f64[2] = 150; return true; }`)
	})
	if busy.InsideMs < 140 || busy.BetweenMs > 100 {
		t.Errorf("a 150 ms busy loop inside process() reads %.0f ms inside and %.0f between", busy.InsideMs, busy.BetweenMs)
	}
	susp := window("planted 250 ms suspend", func() {
		ev(`() => { window.__wctrAudio.suspendFor(250); return true; }`)
	})
	if susp.BetweenMs < 200 || susp.InsideMs > 100 {
		t.Errorf("a context suspended for 250 ms reads %.0f ms between calls and %.0f inside", susp.BetweenMs, susp.InsideMs)
	}
}
