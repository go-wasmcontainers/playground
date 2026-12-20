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
// keeps, for EVERY call, the time it took beyond one render quantum in a running
// sum (no floor: a fault of 5 ms in each of thousands of calls is made of calls
// all far under 10 ms), and in a bounded SharedArrayBuffer the calls that took 10
// ms or more and the calls that came 10 ms or more (plus one render quantum) after
// the previous one ended (to say where the worst ones were, and for the time
// between calls). Nothing of audioring or of the page's sound path changes but
// one option in web/audio.js that hands the buffer to the node when the test set
// window.__wctrAudioProbe.
//
// Resolution: Date.now() steps by 1 ms (Chromium and Firefox alike, measured), so
// a call's duration is read to within 1 ms either way, and the sum of N calls over
// a quantum is read to within N ms. The errors do not cancel: only positive
// excess is summed, so the sum is biased upwards, which makes the rule stricter,
// never looser. The number of such calls is kept to say so (OverCalls).
//
// What the probe cannot separate: time our own main thread or workers take from
// the audio thread (CPU contention, a stall of the page) reads as time "between"
// calls, as does a host that does not run the thread. The AudioContext's state is
// recorded separately (a suspend is not a quiet thread): the time it was not
// running is sampled every 10 ms, and every leave of "running" is counted from
// the page's statechange event (slot 11), which a sample cannot miss.
//
// Known limits of the rule (the verdict is then inconclusive, never a pass):
// "between" sums every long gap, including one the thread later caught up, while
// the loss is net, so inside just under 100 ms plus unrelated gaps can read
// inconclusive, and an intermittent fault of that size can pass on a rerun. A
// device whose callback buffer exceeds about 12.7 ms has its normal batch gaps
// counted as "between", which weakens the clause that subtracts them from the loss.
//
// Buffer (Float64Array): [0] records kept, [1] overflow flag, [2] a busy-wait to
// plant in the next process() call (ms; the verification test's fault), [3]
// calls made, [4] end of the last call, [5] start of the last call (greater than
// [4] while a call is running), [6] sum over all calls of the time beyond one
// quantum, [7] calls that took longer than a quantum, [8] ms the AudioContext was
// not running (a page-side poller), [9] and [10] a fault to plant: [9] ms added to
// each of the next [10] calls, [11] times the AudioContext left "running" (web/audio.js's
// statechange listener), then from [16] triples (start, end, previous end).
const (
	probeRecords  = 2048
	probeHeader   = 16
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
      let busy = p[2];
      if (busy > 0) p[2] = 0;
      if (p[10] > 0) { p[10] -= 1; busy += p[9]; }
      if (busy > 0) { while (Date.now() - t0 < busy) {} }
      const r = super.process(inputs, outputs, parameters);
      const t1 = Date.now();
      p[4] = t1;
      p[3] += 1;
      const q = 128000 / sampleRate;
      if (t1 - t0 > q) { p[6] += t1 - t0 - q; p[7] += 1; }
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
// It also starts the poller that adds to [8] the time the AudioContext was not
// running (suspended or interrupted), judged at the end of each 10 ms tick; a page
// stalled for a while is not counted as stopped when the context ran.
func probeSetupJS() string {
	return fmt.Sprintf(`window.__wctrAudioProbe = (() => {
  const sab = new SharedArrayBuffer(8 * (%d + 3 * %d));
  const f64 = new Float64Array(sab);
  let last = performance.now();
  const tick = setInterval(() => {
    const now = performance.now(), dt = now - last;
    last = now;
    const a = window.__wctrAudio;
    const st = a && a.state ? a.state() : "none";
    if (st === "suspended" || st === "interrupted") f64[8] += dt;
  }, 10);
  return { sab, f64, tick };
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
// (0 for a node's first call only: the previous end is kept whether or not the
// previous call was), in epoch ms.
type probeRec struct{ Start, End, PrevEnd float64 }

// probeRead is what the buffer holds. Over, OverCalls and StoppedMs are running
// sums since the buffer was made: a window is the difference of two reads.
type probeRead struct {
	Calls     float64 // process() calls made
	Overflow  bool    // records were dropped
	LastStart float64
	LastEnd   float64
	Over      float64 // ms beyond one quantum, summed over all calls
	OverCalls float64 // calls that took longer than a quantum
	StoppedMs float64 // ms the AudioContext was not running
	Leaves    float64 // times it left "running" (statechange events)
	Recs      []probeRec
}

var probeReadJS = fmt.Sprintf(`() => {
  const pr = window.__wctrAudioProbe;
  if (!pr) return null;
  const p = pr.f64, n = p[0];
  return { calls: p[3], overflow: p[1] !== 0, lastEnd: p[4], lastStart: p[5], over: p[6], overCalls: p[7], stopped: p[8], leaves: p[11],
    recs: Array.from(p.subarray(%d, %d + 3 * n)) };
}`, probeHeader, probeHeader)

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
		Over      float64   `json:"over"`
		OverCalls float64   `json:"overCalls"`
		Stopped   float64   `json:"stopped"`
		Leaves    float64   `json:"leaves"`
		Recs      []float64 `json:"recs"`
	}
	if err := json.Unmarshal(raw, &j); err != nil {
		return probeRead{}, err
	}
	if len(j.Recs)%3 != 0 {
		return probeRead{}, fmt.Errorf("a record buffer of %d numbers", len(j.Recs))
	}
	rd := probeRead{Calls: j.Calls, Overflow: j.Overflow, LastEnd: j.LastEnd, LastStart: j.LastStart, Over: j.Over, OverCalls: j.OverCalls, StoppedMs: j.Stopped, Leaves: j.Leaves}
	for i := 0; i < len(j.Recs); i += 3 {
		rd.Recs = append(rd.Recs, probeRec{j.Recs[i], j.Recs[i+1], j.Recs[i+2]})
	}
	return rd, nil
}

// probeLoss is what the record says about [from, to] (epoch ms): the time lost
// inside our process() calls (beyond one quantum, all calls) and the time the
// thread did not call us (each gap less the one render quantum a healthy gap
// holds), with the epoch ms of the worst event of each kind, the calls over a
// quantum (the clock's resolution error is up to 1 ms for each) and the ms the
// AudioContext was not running.
type probeLoss struct {
	InsideMs, BetweenMs float64
	InsideAt, BetweenAt float64
	StoppedMs           float64
	Leaves              int // times the AudioContext left "running"
	OverCalls           int
	Calls               int
}

// probeLossOf reads a record for the window. base is the read taken when the
// window opened (the zero value for a buffer made at its start): the running sums
// are cumulative, so a window is a difference. A buffer that saw no call, or that
// dropped records, is an error: a missing record is not time between calls.
// quantumMs is one render quantum (128 frames) at the context's rate.
func probeLossOf(rd, base probeRead, from, to, quantumMs float64) (probeLoss, error) {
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
	// The running sums count every call, the records only the long ones (and tell
	// when): the larger is the time lost inside, never their sum.
	l.InsideMs = max(l.InsideMs, rd.Over-base.Over)
	l.OverCalls = int(rd.OverCalls - base.OverCalls)
	l.StoppedMs = max(0, rd.StoppedMs-base.StoppedMs)
	l.Leaves = int(rd.Leaves - base.Leaves)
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
// than the bound lost in all, but time between process() calls accounts for it to
// within the bound, none of it inside our process() and the context running: the
// cause is not established, and the run says nothing about our code either way).
type soakOutcome int

const (
	outcomePass soakOutcome = iota
	outcomeInconclusive
	outcomeFail
)

func (o soakOutcome) String() string {
	return [...]string{"pass", "inconclusive", "fail"}[o]
}

// maxProbeRuns is how many runs, each in a fresh browser, one test makes to get a
// conclusive measurement.
const maxProbeRuns = 3

// measureUntilConclusive makes up to max runs (numbered from 1), each on a fresh
// browser, and stops at the first that is not inconclusive. A pass or a failure is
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
		t.Error(inconclusiveMsg(maxProbeRuns))
	}
}

// inconclusiveMsg is the failure of max inconclusive runs. It says what was
// measured and that the cause was not: a host that did not run the thread, load
// from our own page and a scheduler are not told apart.
func inconclusiveMsg(runs int) string {
	return fmt.Sprintf("%d runs, each in a fresh browser, lost more than %.0f ms of output each, with time lost between process() calls (cause not established) accounting for it to within %.0f ms and no more than %.0f ms inside process(): the lane cannot say whether the mixer keeps pace", runs, lostOutputBoundMs, lostOutputBoundMs, lostOutputBoundMs)
}

// probeLine is the part of the SOUND line that answers where the time went.
func probeLine(r soakResult) string {
	if !r.ProbeWanted {
		return ""
	}
	if !r.ProbeOK {
		return fmt.Sprintf(", probe: no record (%s)", r.ProbeNote)
	}
	return fmt.Sprintf(", probe: lost inside process() %.1f ms (worst at %s), between calls %.1f ms (worst at %s), unattributed %.1f ms, context not running %.1f ms (%d leaves of running), %d calls (%d calls over a quantum: clock step 1 ms, up to that many ms either way)",
		r.InsideMs, clockAt(r.InsideAt), r.BetweenMs, clockAt(r.BetweenAt), r.LostMs-r.InsideMs-r.BetweenMs, r.StoppedMs, r.Leaves, r.ProbeCalls, r.OverCalls)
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
	plantedVerdicts(t, "chromium/probe", a.eval, func() reading { return streamReading(t, a.page) })
}

// instrumentCheck plants the two faults in a page that plays through the probe
// (eval runs JS in it, failing the test on an error) and checks each is read where
// it was planted. Shared by the Chromium and the Firefox checks.
func instrumentCheck(t *testing.T, ev func(js string) any, quantum float64) {
	t.Helper()
	eval := func(js string) (any, error) { return ev(js), nil }
	window := func(what string, fault func()) probeLoss {
		time.Sleep(time.Second)
		clearFault(t, ev, what)
		base, err := readProbe(eval)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		from := float64(time.Now().UnixMilli())
		fault()
		time.Sleep(time.Second)
		drainFault(t, ev, what, func() { time.Sleep(50 * time.Millisecond) })
		rd, err := readProbe(eval)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		l, err := probeLossOf(rd, base, from, float64(time.Now().UnixMilli()), quantum)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		t.Logf("%s: inside %.0f ms at %s, between %.0f ms at %s, context not running %.0f ms, %d calls (%d over a quantum)", what, l.InsideMs, clockAt(l.InsideAt), l.BetweenMs, clockAt(l.BetweenAt), l.StoppedMs, l.Calls, l.OverCalls)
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
	if susp.BetweenMs < 200 || susp.InsideMs > 100 || susp.StoppedMs < 200 {
		t.Errorf("a context suspended for 250 ms reads %.0f ms between calls, %.0f inside and %.0f not running", susp.BetweenMs, susp.InsideMs, susp.StoppedMs)
	}
	// The probe's limit, measured and not asserted: a 300 ms stall of the PAGE's
	// main thread. The worklet runs on its own thread, so a stall of the main
	// thread alone is expected to lose no sound and to read as nothing; a load that
	// does take the audio thread's CPU reads as time between calls.
	window("planted 300 ms stall of the page's main thread", func() {
		ev(`() => { const e = Date.now() + 300; while (Date.now() < e) {} return true; }`)
	})
	// Faults made of calls all under the record's 10 ms: 400 calls of 5 ms (2 s of
	// them, back to back) and 150 calls of 7 ms. Their time is inside our calls.
	sus := window("planted 5 ms in each of 400 calls", func() {
		ev(`() => { const p = window.__wctrAudioProbe.f64; p[9] = 5; p[10] = 400; return true; }`)
		time.Sleep(2 * time.Second)
	})
	if sus.InsideMs < 500 {
		t.Errorf("5 ms in each of 400 calls reads %.0f ms inside", sus.InsideMs)
	}
	short := window("planted 7 ms in each of 150 calls", func() {
		ev(`() => { const p = window.__wctrAudioProbe.f64; p[9] = 7; p[10] = 150; return true; }`)
	})
	if short.InsideMs < 400 {
		t.Errorf("7 ms in each of 150 calls reads %.0f ms inside", short.InsideMs)
	}
}

// faultJS reads the two planted-fault counters of the probe's buffer ([2] a
// busy-wait still to run, [10] calls still to slow) as "busy/calls".
const faultJS = `() => { const p = window.__wctrAudioProbe.f64; return p[2] + "/" + p[10]; }`

// clearFault zeroes the counters of a fault a page may still hold and fails the
// test unless both read 0: a fault left over from the last check must not slow
// the calls of this one (Firefox counted 46 calls of 7 ms in the next window).
func clearFault(t *testing.T, ev func(js string) any, what string) {
	t.Helper()
	for i := 0; i < 50; i++ {
		ev(`() => { const p = window.__wctrAudioProbe.f64; p[2] = 0; p[10] = 0; return true; }`)
		time.Sleep(20 * time.Millisecond)
		if v := fmt.Sprint(ev(faultJS)); v == "0/0" {
			return
		}
	}
	t.Fatalf("%s: the planted-fault counters did not read 0 (%v)", what, ev(faultJS))
}

// drainFault waits until the planted fault of the last check has been spent, so
// that it ends inside the window that planted it; each runs between two reads.
func drainFault(t *testing.T, ev func(js string) any, what string, each func()) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); each() {
		if fmt.Sprint(ev(faultJS)) == "0/0" {
			return
		}
	}
	t.Errorf("%s: the planted fault was not spent in 20 s (%v)", what, ev(faultJS))
}

// plantedFault is one fault to put in a page that plays through the probe, and
// the time to keep watching after it. want and wantNot are substrings of the
// failure the verdict must give: a fault that fails for another reason is not
// the one the rule holds. done, when set, is a JS predicate that turns true
// when a fault made of a sequence has ended.
type plantedFault struct {
	name    string
	plant   string // JS run in the page
	watch   time.Duration
	want    []string
	wantNot []string
	done    string
}

var plantedFaults = []plantedFault{
	{"suspended-250ms", `() => { window.__wctrAudio.suspendFor(250); return true; }`, time.Second,
		[]string{"the AudioContext was not running"}, []string{"ms lost inside process()"}, ""},
	{"5ms-in-each-of-400-calls", `() => { const p = window.__wctrAudioProbe.f64; p[9] = 5; p[10] = 400; return true; }`, 3 * time.Second,
		[]string{"ms lost inside process()"}, nil, ""},
	{"7ms-in-each-of-150-calls", `() => { const p = window.__wctrAudioProbe.f64; p[9] = 7; p[10] = 150; return true; }`, 2 * time.Second,
		[]string{"ms lost inside process()"}, nil, ""},
	{"one-150ms-busy-loop", `() => { window.__wctrAudioProbe.f64[2] = 150; return true; }`, time.Second,
		[]string{"ms lost inside process()"}, nil, ""},
	// Forty suspends of 1 ms: the state sampled every 10 ms saw 38 ms of them, and
	// 1.6 s of output was lost. Only the statechange events count them all.
	{"40-suspends-of-1ms", `() => { window.__plantDone = false; (async () => { for (let i = 0; i < 40; i++) await window.__wctrAudio.suspendFor(1); window.__plantDone = true; })(); return true; }`, 3 * time.Second,
		[]string{"left running"}, nil, `() => window.__plantDone === true`},
}

// plantedVerdicts puts each fault in a page playing a voices stream through the
// probe and holds the PROBED verdict (soakJudge) to it: each must FAIL, whatever
// the browser. stream reads the page's first stream; ev runs JS in it. The
// verdict of a fault the rule lets go is the test's failure.
func plantedVerdicts(t *testing.T, tag string, ev func(js string) any, stream func() reading) {
	t.Helper()
	read := func() (probeRead, error) { return readProbe(func(js string) (any, error) { return ev(js), nil }) }
	for _, f := range plantedFaults {
		sk := newSoakRunning(tag+"/planted-"+f.name, stream())
		sk.setProbe(read)
		keep := func(d time.Duration) {
			for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(60 * time.Millisecond) {
				sk.note(stream())
			}
		}
		keep(time.Second)
		clearFault(t, ev, f.name)
		ev(f.plant)
		keep(f.watch)
		drainFault(t, ev, f.name, func() { keep(100 * time.Millisecond) })
		if f.done != "" {
			for end := time.Now().Add(20 * time.Second); ev(f.done) != true && time.Now().Before(end); {
				keep(100 * time.Millisecond)
			}
		}
		r := sk.result()
		out, bad := soakJudge(r)
		t.Logf("planted %s: verdict %v: %s", f.name, out, soakLine(r))
		why := strings.Join(bad, " | ")
		if out != outcomeFail {
			t.Errorf("planted fault %s: verdict %v, want fail (lost %.1f ms, inside %.1f, between %.1f, context not running %.1f, %d leaves of running)", f.name, out, r.LostMs, r.InsideMs, r.BetweenMs, r.StoppedMs, r.Leaves)
		} else {
			t.Logf("planted %s refused as it should be: %v", f.name, bad)
			for _, w := range f.want {
				if !strings.Contains(why, w) {
					t.Errorf("planted fault %s failed for the wrong reason: no %q in %v", f.name, w, bad)
				}
			}
			for _, w := range f.wantNot {
				if strings.Contains(why, w) {
					t.Errorf("planted fault %s failed on %q, which is another fault's reason: %v", f.name, w, bad)
				}
			}
		}
	}
}
