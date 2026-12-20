//go:build e2e

package e2e

import (
	"math"
	"strings"
	"testing"
)

// The rule that tells time lost inside process() from time between calls: every branch of probeLossOf, soakJudge and
// measureUntilConclusive, with no browser.

func closeTo(a, b float64) bool { return math.Abs(a-b) < 0.01 }

func TestProbeLossOf(t *testing.T) {
	const q = 128000.0 / 48000 // one render quantum in ms
	rd := func(calls float64, lastStart, lastEnd float64, recs ...probeRec) probeRead {
		return probeRead{Calls: calls, LastStart: lastStart, LastEnd: lastEnd, Recs: recs}
	}
	cases := []struct {
		what            string
		rd              probeRead
		from, to        float64
		inside, between float64
		ok              bool
	}{
		{"nothing slow", rd(1000, 1999, 2000), 1000, 2000, 0, 0, true},
		{"a call that took 150 ms", rd(1000, 1999, 2000, probeRec{1500, 1650, 1498}), 1000, 2000, 150, 0, true},
		{"a gap of 250 ms between calls", rd(1000, 1999, 2000, probeRec{1750, 1751, 1500}), 1000, 2000, 0, 250 - q, true},
		{"both in one record", rd(1000, 1999, 2000, probeRec{1750, 1850, 1500}), 1000, 2000, 100, 250 - q, true},
		{"a call that began before the window is clipped", rd(1000, 1999, 2000, probeRec{1000, 1150, 998}), 1100, 2000, 50, 0, true},
		{"a gap that began before the window is clipped", rd(1000, 1999, 2000, probeRec{1250, 1251, 1000}), 1100, 2000, 0, 150 - q, true},
		{"a record wholly before the window is ignored", rd(1000, 1999, 2000, probeRec{500, 700, 100}), 1000, 2000, 0, 0, true},
		{"the thread stopped calling: a trailing gap is between", rd(1000, 999, 1000), 1000, 1500, 0, 500 - q, true},
		{"a call still running at the end is inside, never between", rd(1000, 1000, 900), 1000, 1500, 500, 0, true},
		{"a short trailing gap is not a loss", rd(1000, 1495, 1496), 1000, 1500, 0, 0, true},
		{"no call ever recorded: the probe is missing", rd(0, 0, 0), 1000, 2000, 0, 0, false},
		{"overflowed: records were dropped", probeRead{Calls: 1000, Overflow: true, LastEnd: 2000, LastStart: 1999}, 1000, 2000, 0, 0, false},
	}
	for _, c := range cases {
		got, err := probeLossOf(c.rd, probeRead{}, c.from, c.to, q)
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", c.what, err, c.ok)
			continue
		}
		if !c.ok {
			continue
		}
		if !closeTo(got.InsideMs, c.inside) || !closeTo(got.BetweenMs, c.between) {
			t.Errorf("%s: inside %.2f between %.2f, want %.2f and %.2f", c.what, got.InsideMs, got.BetweenMs, c.inside, c.between)
		}
	}
	// The worst events are named with their clock time.
	got, _ := probeLossOf(rd(1000, 1999, 2000, probeRec{1100, 1120, 1098}, probeRec{1500, 1650, 1498}, probeRec{1800, 1801, 1700}), probeRead{}, 1000, 2000, q)
	if got.InsideAt != 1500 || got.BetweenAt != 1700 {
		t.Errorf("worst inside at %v and between at %v, want 1500 and 1700", got.InsideAt, got.BetweenAt)
	}
}

// The running sums count every call's time over one quantum, with no floor: a
// fault of 5 ms in every call is made of calls far under the record's 10 ms.
func TestProbeLossOfAccumulators(t *testing.T) {
	const q = 128000.0 / 48000
	at := func(over, overCalls, stopped float64) probeRead {
		return probeRead{Calls: 5000, LastStart: 1999, LastEnd: 2000, Over: over, OverCalls: overCalls, StoppedMs: stopped}
	}
	// Nothing in the records: 750 calls of 5 ms were 2.33 ms over a quantum each.
	got, err := probeLossOf(at(1750, 750, 0), probeRead{}, 1000, 2000, q)
	if err != nil || !closeTo(got.InsideMs, 1750) || got.OverCalls != 750 {
		t.Errorf("sustained 5 ms calls: %+v %v, want inside 1750 over 750 calls", got, err)
	}
	// The sums are cumulative: the window is the difference to the base read.
	got, _ = probeLossOf(at(1750, 750, 0), at(250, 100, 0), 1000, 2000, q)
	if !closeTo(got.InsideMs, 1500) || got.OverCalls != 650 {
		t.Errorf("windowed by the base read: %+v, want inside 1500 over 650 calls", got)
	}
	// The context's leaves from running are counted the same way.
	lv := at(0, 0, 0)
	lv.Leaves = 9
	b := at(0, 0, 0)
	b.Leaves = 4
	if got, _ = probeLossOf(lv, b, 1000, 2000, q); got.Leaves != 5 {
		t.Errorf("leaves of running in the window: %d, want 5", got.Leaves)
	}
	got, _ = probeLossOf(at(0, 0, 300), at(0, 0, 40), 1000, 2000, q)
	if !closeTo(got.StoppedMs, 260) {
		t.Errorf("the context not running: %.1f ms, want 260", got.StoppedMs)
	}
	// A record of a 150 ms call and the sum agree: it is counted once.
	got, _ = probeLossOf(probeRead{Calls: 5000, LastStart: 1999, LastEnd: 2000, Over: 147.33, OverCalls: 1, Recs: []probeRec{{1500, 1650, 1498}}}, probeRead{}, 1000, 2000, q)
	if got.InsideMs < 147 || got.InsideMs > 150.01 || got.InsideAt != 1500 {
		t.Errorf("one 150 ms call is %.1f ms at %v", got.InsideMs, got.InsideAt)
	}
}

func TestSoakJudge(t *testing.T) {
	probed := func(lost, inside, between float64) soakResult {
		return soakResult{Voices: true, Seconds: 65, LostMs: lost, ProbeWanted: true, ProbeOK: true, InsideMs: inside, BetweenMs: between}
	}
	for _, c := range []struct {
		what string
		r    soakResult
		want soakOutcome
		msg  string // a word the failure must hold ("" for none)
	}{
		{"within the bound", probed(50, 10, 40), outcomePass, ""},
		{"over the bound, all of it between calls", probed(150, 10, 140), outcomeInconclusive, ""},
		{"over the bound, inside within it", probed(239, 99, 140), outcomeInconclusive, ""},
		{"inside over the bound", probed(150, 120, 30), outcomeFail, "inside process()"},
		{"inside over the bound with the total within it is still the bound", probed(80, 120, 0), outcomeFail, "inside process()"},
		{"inside exactly at the bound", probed(150, 100, 50), outcomeInconclusive, ""},
		{"a missing record, little lost", soakResult{Voices: true, Seconds: 65, LostMs: 5, ProbeWanted: true, ProbeNote: "no call recorded"}, outcomeFail, "no record"},
		{"a missing record, much lost, is not between calls", soakResult{Voices: true, Seconds: 65, LostMs: 300, ProbeWanted: true, ProbeNote: "overflowed"}, outcomeFail, "no record"},
		// The reviewers' holes (playground#108): none of these is between-call time.
		{"5 ms in every call: 1501 ms lost, none inside a record, none between", probed(1501, 0, 0), outcomeFail, "not explained"},
		{"150 calls of 7 ms: 804 ms lost, none between", probed(804, 0, 0), outcomeFail, "not explained"},
		{"a loss with only part of it between calls: the rest is over the bound", probed(262, 0, 140), outcomeFail, "not explained"},
		{"a loss explained by between-call time to within the bound", probed(262, 0, 170), outcomeInconclusive, ""},
		{"the unexplained part exactly at the bound", probed(250, 0, 150), outcomeInconclusive, ""},
		{"a context that was not running is a failure, not a quiet thread", func() soakResult { r := probed(255, 0, 253); r.StoppedMs = 250; return r }(), outcomeFail, "not running"},
		{"a short pause of the context is read as the host's", func() soakResult { r := probed(150, 0, 140); r.StoppedMs = 10; return r }(), outcomeInconclusive, ""},
		// Short suspends fall between the 10 ms samples of the state; the context's
		// statechange events do not (playground#108, review B).
		{"40 suspends of 1 ms: the state samples saw 38 ms, the events saw 40 leaves", func() soakResult { r := probed(1592, 0, 1573); r.StoppedMs = 38; r.Leaves = 40; return r }(), outcomeFail, "left running"},
		{"a single leave of running, however short", func() soakResult { r := probed(150, 0, 140); r.Leaves = 1; return r }(), outcomeFail, "left running"},
		{"no leave: the loss stays the host's", func() soakResult { r := probed(150, 0, 140); r.Leaves = 0; return r }(), outcomeInconclusive, ""},
		{"not probed: the old rule", soakResult{Voices: true, Seconds: 65, LostMs: 150}, outcomeFail, "lost 150 ms"},
		{"not probed, within the bound", soakResult{Voices: true, Seconds: 65, LostMs: 50}, outcomePass, ""},
	} {
		got, bad := soakJudge(c.r)
		if got != c.want {
			t.Errorf("%s: outcome %v (%v), want %v", c.what, got, bad, c.want)
			continue
		}
		if c.msg == "" && len(bad) != 0 {
			t.Errorf("%s: unexpected failures %v", c.what, bad)
		}
		if c.msg != "" && !strings.Contains(strings.Join(bad, "\n"), c.msg) {
			t.Errorf("%s: failures %v lack %q", c.what, bad, c.msg)
		}
	}
	// A missing record never reads as "between calls".
	_, bad := soakJudge(soakResult{Voices: true, LostMs: 300, ProbeWanted: true, ProbeNote: "overflowed"})
	if strings.Contains(strings.Join(bad, "\n"), "between") {
		t.Errorf("a missing record was called between calls: %v", bad)
	}
	// Another failure outranks an inconclusive loss.
	r := probed(150, 10, 140)
	r.Starved = 1
	if got, bad := soakJudge(r); got != outcomeFail || len(bad) != 1 {
		t.Errorf("starved with an inconclusive loss: %v %v", got, bad)
	}
	r = probed(150, 10, 140)
	r.NeverRendered = true
	if got, _ := soakJudge(r); got != outcomeFail {
		t.Errorf("a worklet that never rendered with an inconclusive loss: %v", got)
	}
	// soakVerdict (the failure list the older tests use) is the same list.
	if bad := soakVerdict(probed(150, 10, 140)); len(bad) != 0 {
		t.Errorf("an inconclusive run is listed as failing: %v", bad)
	}
}

func TestSoakLineProbe(t *testing.T) {
	r := soakResult{Lane: "l", Voices: true, LostMs: 109, ProbeWanted: true, ProbeOK: true, InsideMs: 3.5, BetweenMs: 105.5,
		InsideAt: 1797724380880, BetweenAt: 1797724381364, ProbeCalls: 20000}
	got := soakLine(r)
	for _, want := range []string{"inside process() 3.5 ms", "between calls 105.5 ms", "20000 calls", ":"} {
		if !strings.Contains(got, want) {
			t.Errorf("the SOUND line lacks %q: %s", want, got)
		}
	}
	// The remainder: what neither inside nor between accounts for (109 - 3.5 - 105.5 = 0).
	r.LostMs, r.InsideMs, r.BetweenMs, r.OverCalls, r.StoppedMs = 162.5, 0, 117, 12, 0
	got = soakLine(r)
	for _, want := range []string{"unattributed 45.5 ms", "12 calls over a quantum", "context not running 0.0 ms", "clock step"} {
		if !strings.Contains(got, want) {
			t.Errorf("the SOUND line lacks %q: %s", want, got)
		}
	}
	m := soakLine(soakResult{Lane: "l", Voices: true, ProbeWanted: true, ProbeNote: "overflowed"})
	if !strings.Contains(m, "no record (overflowed)") || strings.Contains(m, "between calls 0") {
		t.Errorf("a missing record is printed as a measurement: %s", m)
	}
	if strings.Contains(soakLine(soakResult{Lane: "l", Voices: true}), "probe") {
		t.Error("an unprobed soak prints a probe")
	}
}

func TestMeasureUntilConclusive(t *testing.T) {
	seq := func(os ...soakOutcome) (func(int) soakOutcome, *int) {
		n := 0
		return func(i int) soakOutcome {
			if i != n+1 {
				t.Errorf("run %d called after %d", i, n)
			}
			n++
			return os[n-1]
		}, &n
	}
	for _, c := range []struct {
		what  string
		runs  []soakOutcome
		want  soakOutcome
		calls int
	}{
		{"a pass at once", []soakOutcome{outcomePass}, outcomePass, 1},
		{"a failure is final", []soakOutcome{outcomeFail}, outcomeFail, 1},
		{"inconclusive then pass", []soakOutcome{outcomeInconclusive, outcomePass}, outcomePass, 2},
		{"two inconclusive then pass", []soakOutcome{outcomeInconclusive, outcomeInconclusive, outcomePass}, outcomePass, 3},
		{"inconclusive then fail", []soakOutcome{outcomeInconclusive, outcomeFail}, outcomeFail, 2},
		{"three inconclusive", []soakOutcome{outcomeInconclusive, outcomeInconclusive, outcomeInconclusive}, outcomeInconclusive, 3},
	} {
		run, n := seq(c.runs...)
		got := measureUntilConclusive(3, run)
		if got != c.want || *n != c.calls {
			t.Errorf("%s: %v after %d runs, want %v after %d", c.what, got, *n, c.want, c.calls)
		}
	}
	// A message names what was measured, never a cause it did not establish.
	msg := inconclusiveMsg(3)
	if !strings.Contains(msg, "cause not established") || !strings.Contains(msg, "3") || strings.Contains(msg, "not scheduled") || strings.Contains(msg, "fresh page") {
		t.Errorf("the message for three inconclusive runs: %q", msg)
	}
}
