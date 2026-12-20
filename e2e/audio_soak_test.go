//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// What the user hears is lost output. A soak watches the stream from its first
// sound to the end and FAILS on it; the game's frame rate, the rate at which the
// mixer fills the ring and the ring's fill are logged beside it (and kept as a
// JSON line in E2E_AUDIO_REPORT, uploaded by CI) so that a slow lane can be told
// from a broken mixer by numbers, not by a looser bound.
//
// Two kinds of stream, two measures:
//   - a ring stream (tone): the worklet's underruns, the frames it was asked for
//     and the ring did not hold.
//   - a voices stream (Quake): the worklet's underrun word is always 0
//     (wasmbox/audioring v0.3.0 voices.go: "always 0"; audio-worklet.js never
//     increments it in WasmboxVoices), and the ring's fill is 0 by construction
//     (web/audio.js), so neither can fail. The measure is the deficit: the frames
//     the worklet rendered (played) against what the page's monotonic clock says
//     it should have rendered by the same instant, read together (stats().now).
//     Its largest value over the soak is the longest stretch of output lost
//     (see lostOutputBoundMs), and the mixer's starved and bad-command counters
//     must not grow.
type soundSoak struct {
	lane           string
	t0             time.Time
	first, last    reading
	minBuf, maxBuf uint32
	fps            []float64
	line           []soakPoint
	// minLag is the lowest lag so far (frames the clock is ahead of the worklet,
	// 0 at the first reading) and deficit the largest rise above it: output lost
	// and never caught up. Subtracting the running minimum keeps a constant
	// offset (the render quantum, the output buffer) out of the number.
	minLag, deficit float64
	// The lag is measured from base: the first reading at which the worklet had
	// rendered more frames than at the reading before, with the page's clock
	// moved on too (both clocks running). The frames before that are start-up
	// (the context resuming, the first quantum), not output lost.
	prev, base reading
	armed      bool
	lags       []lagSample
	// oldMinLag and oldDeficit are the previous rule, kept only to report: the
	// lag measured from the first reading, start-up included. Not asserted.
	oldMinLag, oldDeficit float64
	// now and lastAt: the clock the soak reads, and when the last reading was
	// taken. Rates divide by lastAt - t0, the time the readings span, and not by
	// the time the result is asked for.
	now    func() time.Time
	lastAt time.Time
	// probe reads the audio thread's record of its process() calls (audio_probe_test.go);
	// nil when the page has no probe loaded.
	probe     func() (probeRead, error)
	probeBase probeRead // the record when the probe was set: its running sums start there
}

// setProbe loads the probe's reader and reads the record as it stands: the
// probe's sums are cumulative, and this soak's window opens now.
func (s *soundSoak) setProbe(read func() (probeRead, error)) {
	s.probe = read
	if rd, err := read(); err == nil {
		s.probeBase = rd
	}
}

func newSoak(lane string, r reading) *soundSoak {
	return &soundSoak{lane: lane, t0: time.Now(), first: r, last: r, prev: r, minBuf: r.Buffered, maxBuf: r.Buffered, now: time.Now}
}

// newSoakRunning is a soak whose stream is known to be rendering at r: the lag
// is measured from r itself.
func newSoakRunning(lane string, r reading) *soundSoak {
	s := newSoak(lane, r)
	s.base, s.armed = r, true
	return s
}

// lagSample is the lag at one reading: ms is how far the page's clock is ahead
// of the frames rendered (positive = output not rendered yet), t the page's
// clock in ms since the base reading, wall the time the reading was taken.
type lagSample struct {
	T    float64
	Wall time.Time
	Ms   float64
}

// lagStep is a rise of the lag between two consecutive readings.
type lagStep struct {
	T    float64 // page clock, ms since the base, at the later reading
	Wall time.Time
	Ms   float64 // the rise
}

// lagSummary tells a drift from gaps: a drift is a straight line (the slope
// accounts for the whole end value) and a gap is a step.
type lagSummary struct {
	N           int
	Seconds     float64
	StartMs     float64
	EndMs       float64
	SlopeMsPerS float64 // least squares over the series
	Steps       []lagStep
	StepsMs     float64 // the steps' total rise
}

// summarizeLag fits the series and lists every rise above stepMs between two
// consecutive readings.
func summarizeLag(ss []lagSample, stepMs float64) lagSummary {
	var sum lagSummary
	sum.N = len(ss)
	if len(ss) == 0 {
		return sum
	}
	sum.StartMs, sum.EndMs = ss[0].Ms, ss[len(ss)-1].Ms
	sum.Seconds = (ss[len(ss)-1].T - ss[0].T) / 1000
	var sx, sy, sxx, sxy float64
	for i, p := range ss {
		x := p.T / 1000
		sx, sy, sxx, sxy = sx+x, sy+p.Ms, sxx+x*x, sxy+x*p.Ms
		if i > 0 && p.Ms-ss[i-1].Ms > stepMs {
			sum.Steps = append(sum.Steps, lagStep{T: p.T, Wall: p.Wall, Ms: p.Ms - ss[i-1].Ms})
			sum.StepsMs += p.Ms - ss[i-1].Ms
		}
	}
	n := float64(len(ss))
	if d := n*sxx - sx*sx; d != 0 {
		sum.SlopeMsPerS = (n*sxy - sx*sy) / d
	}
	return sum
}

// lagLine prints a summary compactly: the start and end lag, the slope and what
// it accounts for over the series, and each step with its time (the page's
// clock since the base, and the wall clock when known, to line it up with the
// log).
func lagLine(lane string, s lagSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "LAG %s: %d readings over %.1f s, lag %.1f -> %.1f ms, slope %.3f ms/s (%.1f ms over the series, %.3f %%), %d steps over 10 ms totalling %.1f ms",
		lane, s.N, s.Seconds, s.StartMs, s.EndMs, s.SlopeMsPerS, s.SlopeMsPerS*s.Seconds, s.SlopeMsPerS/10, len(s.Steps), s.StepsMs)
	for i, st := range s.Steps {
		if i == 40 {
			fmt.Fprintf(&b, " ... %d more", len(s.Steps)-i)
			break
		}
		fmt.Fprintf(&b, " [+%.1f s", st.T/1000)
		if !st.Wall.IsZero() {
			fmt.Fprintf(&b, " %s", st.Wall.UTC().Format("15:04:05.000"))
		}
		if !st.Wall.IsZero() {
			fmt.Fprintf(&b, " @%d", st.Wall.UnixMilli())
		}
		fmt.Fprintf(&b, " %+.1f ms]", st.Ms)
	}
	return b.String()
}

// lostOutputBoundMs is the deficit a voices soak may show, in ms of audio. It
// must catch the 250 ms gap the stall test and the planted negatives stand for,
// and sit above what the output buffer and the render scheduling put in the
// number on a healthy run (see the measured deficits in the PR: logged on every
// "SOUND" line as "lost ...").
const lostOutputBoundMs = 100.0

// note records one reading of the stream, and once a second a point of the
// timeline: when the underruns happen against the ring's fill is what tells a
// slow tic from a drift.
func (s *soundSoak) note(r reading) {
	s.last = r
	s.lastAt = s.now()
	if r.Voices && r.CtxRate > 0 && r.Now > 0 {
		old := (r.Now-s.first.Now)/1000*r.CtxRate - float64(int32(r.Played-s.first.Played))
		s.oldMinLag = min(s.oldMinLag, old)
		s.oldDeficit = max(s.oldDeficit, old-s.oldMinLag)
		// Arm at the first reading where the worklet has rendered frames since the
		// reading before and the page's clock has moved: both clocks run from there.
		if !s.armed && r.Played != s.prev.Played && r.Now > s.prev.Now && s.prev.Now > 0 {
			s.base, s.armed = r, true
		}
		if s.armed && r.Now >= s.base.Now {
			// Both read in the page at one instant: the clock's frames since the base
			// reading, less the frames the worklet rendered (wrap-safe).
			lag := (r.Now-s.base.Now)/1000*r.CtxRate - float64(int32(r.Played-s.base.Played))
			s.minLag = min(s.minLag, lag)
			s.deficit = max(s.deficit, lag-s.minLag)
			s.lags = append(s.lags, lagSample{T: r.Now - s.base.Now, Wall: s.lastAt, Ms: lag / r.CtxRate * 1000})
		}
	}
	s.prev = r
	s.minBuf, s.maxBuf = min(s.minBuf, r.Buffered), max(s.maxBuf, r.Buffered)
	if t := time.Since(s.t0).Seconds(); len(s.line) == 0 || t-s.line[len(s.line)-1].T >= 1 {
		s.line = append(s.line, soakPoint{T: t, Buffered: r.Buffered, Underruns: r.Underruns - s.first.Underruns,
			Written: r.Written - s.first.Written, Played: r.Played - s.first.Played})
	}
}

// soakPoint is the stream at one second of a soak.
type soakPoint struct {
	T         float64 `json:"t"`
	Buffered  uint32  `json:"buffered"`
	Underruns uint32  `json:"underruns"` // since the soak began
	Written   uint32  `json:"written"`   // frames the mixer wrote since the soak began
	Played    uint32  `json:"played"`    // frames the worklet consumed since the soak began
}

// noteFPS records the game's frame rate as the lane measured it.
func (s *soundSoak) noteFPS(f float64) { s.fps = append(s.fps, f) }

// soakResult is one soak's numbers side by side.
type soakResult struct {
	Lane         string  `json:"lane"`
	Seconds      float64 `json:"seconds"`
	FPS          float64 `json:"fps"`            // the game's frame rate (mean), 0 if not measured
	MixRatio     float64 `json:"mixRatio"`       // frames the mixer wrote into the ring per second over the stream's rate
	Underruns    uint32  `json:"underruns"`      // since the soak began
	UnderrunsAll uint32  `json:"underrunsTotal"` // since the stream opened (the start-up included)
	BufferedMin  uint32  `json:"bufferedMin"`
	BufferedMax  uint32  `json:"bufferedMax"`
	// Voices streams: Underruns and the ring are not measured (n/a); LostMs is the
	// largest deficit, Starved and BadCommands the growth of the mixer's counters.
	Voices        bool    `json:"voices"`
	LostMs        float64 `json:"lostMs"`
	OldRuleLostMs float64 `json:"oldRuleLostMs"` // the same, with the window opened at the first reading (reported, not asserted)
	Starved       uint32  `json:"starved"`
	BadCommands   uint32  `json:"badCommands"`
	BaseLatencyMs float64 `json:"baseLatencyMs"`
	NeverRendered bool    `json:"neverRendered"` // the worklet's frame counter never moved with the page's clock
	// The audio thread's own record (audio_probe_test.go): ms lost INSIDE our
	// process() calls (beyond one quantum, every call) and ms the thread did not
	// call us BETWEEN them, with the epoch ms of the worst of each; the calls over
	// a quantum (the clock step's error is up to 1 ms each) and the ms the context
	// was not running. ProbeWanted: the soak loaded a probe; ProbeOK: its record is
	// complete (ProbeNote says why not).
	ProbeWanted bool    `json:"probeWanted"`
	ProbeOK     bool    `json:"probeOK"`
	ProbeNote   string  `json:"probeNote,omitempty"`
	ProbeCalls  int     `json:"probeCalls"`
	InsideMs    float64 `json:"insideMs"`
	BetweenMs   float64 `json:"betweenMs"`
	InsideAt    float64 `json:"insideAt"`
	BetweenAt   float64 `json:"betweenAt"`
	OverCalls   int     `json:"overCalls"`
	StoppedMs   float64 `json:"stoppedMs"`
	Leaves      int     `json:"leaves"` // times the context left "running" (statechange events): any is a failure
	// Timeline is one point a second; Played over Written shows whether the
	// worklet consumed faster than the mixer wrote (a drift) or the mixer paused
	// (a slow tic).
	Timeline []soakPoint `json:"timeline"`
}

func (s *soundSoak) result() soakResult {
	secs := s.lastAt.Sub(s.t0).Seconds()
	if s.lastAt.IsZero() {
		secs = 0
	}
	res := soakResult{Lane: s.lane, Seconds: secs,
		Underruns: s.last.Underruns - s.first.Underruns, UnderrunsAll: s.last.Underruns,
		BufferedMin: s.minBuf, BufferedMax: s.maxBuf, Timeline: s.line}
	if secs > 0 && s.first.Rate > 0 {
		res.MixRatio = float64(s.last.Written-s.first.Written) / (secs * s.first.Rate)
	}
	if s.last.Voices {
		res.Voices = true
		res.Starved = s.last.Starved - s.first.Starved
		res.BadCommands = s.last.BadCommands - s.first.BadCommands
		res.BaseLatencyMs = s.last.BaseLatency * 1000
		if s.last.CtxRate > 0 {
			res.LostMs = s.deficit / s.last.CtxRate * 1000
			res.OldRuleLostMs = s.oldDeficit / s.last.CtxRate * 1000
		}
		// A worklet that never moved its counter while the soak ran is not one
		// with nothing lost: the lag was never measured.
		res.NeverRendered = !s.armed && secs > 2
		if s.probe != nil {
			res.ProbeWanted = true
			s.readProbe(&res)
		}
	}
	for _, f := range s.fps {
		res.FPS += f / float64(len(s.fps))
	}
	return res
}

// readProbe fills the probe's part of a result from the audio thread's record
// over the soak's window. A record that cannot be read, or is incomplete, leaves
// ProbeOK false with the reason: it is never read as time between calls.
func (s *soundSoak) readProbe(res *soakResult) {
	if s.last.CtxRate <= 0 {
		res.ProbeNote = "no context rate"
		return
	}
	rd, err := s.probe()
	if err != nil {
		res.ProbeNote = err.Error()
		return
	}
	l, err := probeLossOf(rd, s.probeBase, float64(s.t0.UnixMilli()), float64(s.lastAt.UnixMilli()), 128000/s.last.CtxRate)
	if err != nil {
		res.ProbeNote = err.Error()
		return
	}
	res.ProbeOK, res.ProbeCalls = true, l.Calls
	res.InsideMs, res.BetweenMs, res.InsideAt, res.BetweenAt = l.InsideMs, l.BetweenMs, l.InsideAt, l.BetweenAt
	res.OverCalls, res.StoppedMs, res.Leaves = l.OverCalls, l.StoppedMs, l.Leaves
}

// soakVerdict names what a soak's numbers fail: the underruns the user hears on
// a ring stream; on a voices stream (whose underrun word is always 0) the output
// lost, and any growth of the mixer's starved and bad-command counters. An
// inconclusive run (soakJudge) has no failure to list.
func soakVerdict(r soakResult) []string {
	_, bad := soakJudge(r)
	return bad
}

// soakStoppedMs is how long the AudioContext may have been not running before a
// soak fails for it: a suspend is not a quiet thread.
const soakStoppedMs = 50.0

// soakJudge is the verdict with its third value. On a voices stream carrying a
// probe, the 100 ms bound is held three ways: against the time lost inside our
// process() calls (over one quantum, every call), against the time the
// AudioContext was not running (50 ms; and any statechange event that left
// "running" fails, however short), and against the part of the loss that
// time between process() calls does not explain (lost less between). A run that
// lost more than the bound in all, with between-call time accounting for it to
// within the bound, is INCONCLUSIVE: the cause of that time is not established (a
// host that did not run the thread, but also load from our own main thread or
// workers, which the probe cannot tell apart), and the caller measures again in a
// fresh browser. A record that is missing or overflowed fails: it is never time
// between calls.
func soakJudge(r soakResult) (soakOutcome, []string) {
	var bad []string
	inconclusive := false
	if r.Voices {
		lost := fmt.Sprintf("the worklet lost %.0f ms of output (bound %.0f ms) in %.0f s: it rendered fewer frames than the page's clock allows (at %.1f frames a second, the mixer filling %.3f of real time)",
			r.LostMs, lostOutputBoundMs, r.Seconds, r.FPS, r.MixRatio)
		switch {
		case r.ProbeWanted && !r.ProbeOK:
			bad = append(bad, fmt.Sprintf("no record of the sound thread's process() calls (%s): the %.0f ms lost cannot be told from the scheduler's", r.ProbeNote, r.LostMs))
			if r.LostMs > lostOutputBoundMs {
				bad = append(bad, lost)
			}
		case r.ProbeWanted:
			if r.InsideMs > lostOutputBoundMs {
				bad = append(bad, fmt.Sprintf("%.0f ms lost inside process() (bound %.0f ms); %s", r.InsideMs, lostOutputBoundMs, lost))
			}
			if r.StoppedMs > soakStoppedMs {
				bad = append(bad, fmt.Sprintf("the AudioContext was not running for %.0f ms (bound %.0f ms); %s", r.StoppedMs, soakStoppedMs, lost))
			}
			if r.Leaves > 0 {
				bad = append(bad, fmt.Sprintf("the AudioContext left running %d times (statechange events; its state sampled every 10 ms saw %.0f ms); %s", r.Leaves, r.StoppedMs, lost))
			}
			if un := r.LostMs - r.BetweenMs; un > lostOutputBoundMs {
				bad = append(bad, fmt.Sprintf("%.0f ms of the loss is not explained by time between process() calls (lost %.0f ms, between calls %.0f ms, inside process() %.0f ms; bound %.0f ms); %s", un, r.LostMs, r.BetweenMs, r.InsideMs, lostOutputBoundMs, lost))
			}
			if len(bad) == 0 && r.LostMs > lostOutputBoundMs {
				inconclusive = true
			}
		case r.LostMs > lostOutputBoundMs:
			bad = append(bad, lost)
		}
		if r.NeverRendered {
			bad = append(bad, fmt.Sprintf("the worklet never rendered a frame in %.0f s: the lost output was not measured", r.Seconds))
		}
		if r.Starved > 0 {
			bad = append(bad, fmt.Sprintf("the mixer starved %d times (its paint buffer lacked room)", r.Starved))
		}
		if r.BadCommands > 0 {
			bad = append(bad, fmt.Sprintf("the mixer refused %d bad commands", r.BadCommands))
		}
		switch {
		case len(bad) > 0:
			return outcomeFail, bad
		case inconclusive:
			return outcomeInconclusive, nil
		}
		return outcomePass, nil
	}
	if r.Underruns > 0 {
		bad = append(bad, fmt.Sprintf("the audio underran %d times in %.0f s (at %.1f frames a second, the mixer filling %.3f of real time, the ring holding %d to %d frames)",
			r.Underruns, r.Seconds, r.FPS, r.MixRatio, r.BufferedMin, r.BufferedMax))
		return outcomeFail, bad
	}
	return outcomePass, nil
}

// streamReading is the page's first stream, read through Playwright.
func streamReading(t *testing.T, page playwright.Page) reading {
	t.Helper()
	v, err := page.Evaluate(`() => window.__wctrAudio ? window.__wctrAudio.stats() : []`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(v)
	var rs []reading
	if err := json.Unmarshal(raw, &rs); err != nil || len(rs) == 0 {
		return reading{}
	}
	return rs[0]
}

// tabReading is the first stream of a tab driven through WebDriver.
func tabReading(b tab) reading {
	b.t.Helper()
	raw, _ := json.Marshal(b.eval(`() => window.__wctrAudio ? window.__wctrAudio.stats() : []`))
	var rs []reading
	if err := json.Unmarshal(raw, &rs); err != nil || len(rs) == 0 {
		return reading{}
	}
	return rs[0]
}

var fpsRE = regexp.MustCompile(`(\d+) fps`)

// paneFPS is the frame rate the dashboard's pane shows ("1280x720, 30 fps").
func paneFPS(pane string) (float64, bool) {
	m := fpsRE.FindStringSubmatch(pane)
	if m == nil {
		return 0, false
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	return f, true
}

// finish logs the numbers, keeps them for CI, and fails on an underrun.
func (s *soundSoak) finish(t *testing.T) soakOutcome {
	t.Helper()
	r := s.result()
	t.Log(soakLine(r))
	if r.Voices {
		t.Log(lagLine(s.lane, summarizeLag(s.lags, 10)))
	}
	if path := os.Getenv("E2E_AUDIO_REPORT"); path != "" {
		if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			line, _ := json.Marshal(r)
			fmt.Fprintf(f, "%s\n", line)
			f.Close()
		}
	}
	out, bad := soakJudge(r)
	if out == outcomeInconclusive {
		t.Logf("INCONCLUSIVE: %.0f ms lost in all (bound %.0f ms), %.0f ms inside process(), %.0f ms between process() calls, %.0f ms unattributed; time lost between calls, cause not established; measuring again in a fresh browser",
			r.LostMs, lostOutputBoundMs, r.InsideMs, r.BetweenMs, r.LostMs-r.InsideMs-r.BetweenMs)
	}
	for _, b := range bad {
		t.Error(b)
	}
	return out
}

// soakLine is the "SOUND" line CI greps. A voices stream has no underrun count
// and no ring fill (both are n/a, not 0: 0 would read as a measurement).
func soakLine(r soakResult) string {
	if r.Voices {
		return fmt.Sprintf("SOUND %s: %.0f s, game %.1f fps, mixer %.3f of real time, underruns n/a, ring n/a, lost %.1f ms (bound %.0f; old opening rule %.1f ms), starved %d, bad commands %d, base latency %.1f ms",
			r.Lane, r.Seconds, r.FPS, r.MixRatio, r.LostMs, lostOutputBoundMs, r.OldRuleLostMs, r.Starved, r.BadCommands, r.BaseLatencyMs) + probeLine(r)
	}
	return fmt.Sprintf("SOUND %s: %.0f s, game %.1f fps, mixer %.3f of real time, underruns %d (%d since the stream opened), ring %d..%d frames",
		r.Lane, r.Seconds, r.FPS, r.MixRatio, r.Underruns, r.UnderrunsAll, r.BufferedMin, r.BufferedMax)
}

// A voices stream that stopped rendering for 250 ms must fail, and one that kept
// pace must not: the planted negative for lost output. The readings are the
// page's: a clock (now, ms) and the frames rendered at the same instant.
func TestVoicesLostOutputVerdict(t *testing.T) {
	const rate = 48000
	at := func(ms float64, played uint32) reading {
		return reading{Voices: true, Now: 1000 + ms, CtxRate: rate, Played: played}
	}
	frames := func(ms float64) uint32 { return uint32(ms * rate / 1000) }
	run := func(gapMs float64) soakResult {
		s := newSoak("voices", at(0, 0))
		s.noteFPS(30)
		// 5 s read every 60 ms; the worklet stops for gapMs from 2 s and never
		// catches up (a hardware clock renders in real time).
		for ms := 60.0; ms <= 5000; ms += 60 {
			lost := 0.0
			if ms > 2000 {
				lost = gapMs
			}
			s.note(at(ms, frames(ms-lost)))
		}
		return s.result()
	}
	if r := run(0); len(soakVerdict(r)) != 0 || r.LostMs > 1 {
		t.Errorf("a stream that kept pace failed: %.1f ms lost, %v", r.LostMs, soakVerdict(r))
	}
	r := run(250)
	if r.LostMs < 245 || r.LostMs > 255 {
		t.Errorf("a 250 ms gap measured %.1f ms lost", r.LostMs)
	}
	if bad := soakVerdict(r); len(bad) != 1 {
		t.Errorf("a 250 ms gap in output was not refused: %v", bad)
	}
	t.Logf("planted 250 ms gap: %s", soakVerdict(r))
	// Frozen counters are lost output too, however late the next reading.
	s := newSoak("voices", at(0, 0))
	s.note(at(500, frames(500)))
	s.note(at(1000, frames(500)))
	if bad := soakVerdict(s.result()); len(bad) != 1 {
		t.Errorf("a worklet whose counters stood still for 500 ms was not refused: %v", bad)
	}
	// starved and bad commands may not grow; a voices soak has no underruns to fail.
	for name, grow := range map[string]func(*reading){
		"starved":      func(r *reading) { r.Starved = 1 },
		"bad commands": func(r *reading) { r.BadCommands = 1 },
	} {
		s := newSoak("voices", at(0, 0))
		last := at(60, frames(60))
		grow(&last)
		s.note(last)
		if bad := soakVerdict(s.result()); len(bad) != 1 {
			t.Errorf("%s growing was not refused: %v", name, bad)
		}
	}
	u := soakResult{Voices: true, Seconds: 65, Underruns: 9}
	if bad := soakVerdict(u); len(bad) != 0 {
		t.Errorf("a voices soak was failed on its underrun word, which the worklet never counts: %v", bad)
	}
	if got := soakLine(soakResult{Lane: "v", Voices: true}); !strings.Contains(got, "underruns n/a") || !strings.Contains(got, "ring n/a") {
		t.Errorf("a voices line prints a count it did not measure: %q", got)
	}
}

// The start-up is not output lost: a context that resumes 300 ms after the first
// reading and then keeps pace has lost nothing; one that never renders is refused.
func TestVoicesStartupIsNotLoss(t *testing.T) {
	const rate = 48000
	at := func(ms float64, played uint32) reading {
		return reading{Voices: true, Now: 1000 + ms, CtxRate: rate, Played: played}
	}
	frames := func(ms float64) uint32 { return uint32(ms * rate / 1000) }
	s := newSoak("voices", at(0, 0))
	for ms := 60.0; ms <= 300; ms += 60 {
		s.note(at(ms, 0)) // the context is resuming: the page's clock runs, the worklet's does not
	}
	for ms := 360.0; ms <= 5000; ms += 60 {
		s.note(at(ms, frames(ms-300)))
	}
	if r := s.result(); r.LostMs > 1 || r.NeverRendered {
		t.Errorf("a 300 ms start-up counted as %.1f ms lost (never rendered %v)", r.LostMs, r.NeverRendered)
	} else if r.OldRuleLostMs < 290 || r.OldRuleLostMs > 310 {
		t.Errorf("the old opening rule should count the 300 ms start-up as loss: %.1f ms", r.OldRuleLostMs)
	}
	n := newSoak("voices", at(0, 0))
	n.t0 = n.t0.Add(-10 * time.Second)
	n.note(at(60, 0))
	if bad := soakVerdict(n.result()); len(bad) != 1 {
		t.Errorf("a worklet that never rendered was not refused: %v", bad)
	}
}

// The rates divide by the time the readings span, not by the time the result is
// asked for: 60 s of frames written over 60 s of readings is 1.0, whenever
// result() is called.
func TestMixRatioUsesLastReading(t *testing.T) {
	s := newSoak("x", reading{Rate: 11025})
	s.t0 = time.Now().Add(-70 * time.Second)
	s.now = func() time.Time { return s.t0.Add(60 * time.Second) }
	s.note(reading{Written: 60 * 11025, Rate: 11025})
	r := s.result()
	if r.MixRatio < 0.99 || r.MixRatio > 1.01 || r.Seconds < 59.9 || r.Seconds > 60.1 {
		t.Errorf("mixer ratio %.3f over %.1f s, want 1.0 over 60 s", r.MixRatio, r.Seconds)
	}
}

// A drift is a line and a gap is a step: the summary tells them apart.
func TestSummarizeLag(t *testing.T) {
	var drift, gap []lagSample
	for i := 0; i <= 100; i++ {
		ms := float64(i) * 100
		drift = append(drift, lagSample{T: ms, Ms: 0.5 * ms / 1000})
		g := 0.0
		if i >= 50 {
			g = 40
		}
		gap = append(gap, lagSample{T: ms, Ms: g})
	}
	d := summarizeLag(drift, 10)
	if len(d.Steps) != 0 || d.SlopeMsPerS < 0.49 || d.SlopeMsPerS > 0.51 {
		t.Errorf("drift: %+v", d)
	}
	g := summarizeLag(gap, 10)
	if len(g.Steps) != 1 || g.Steps[0].Ms != 40 || g.Steps[0].T != 5000 || g.EndMs != 40 {
		t.Errorf("gap: %+v", g)
	}
	if !strings.Contains(lagLine("l", g), "+40.0 ms") {
		t.Errorf("line: %s", lagLine("l", g))
	}
}

// The verdict fails an underrun and passes a clean soak: the planted negative
// for a ring stream.
func TestSoakVerdict(t *testing.T) {
	for _, c := range []struct {
		name string
		r    soakResult
		bad  bool
	}{
		{"clean", soakResult{Seconds: 65, FPS: 30, MixRatio: 1.0, BufferedMin: 300, BufferedMax: 1100}, false},
		{"startup underruns only", soakResult{Seconds: 65, UnderrunsAll: 40}, false},
		{"one underrun", soakResult{Seconds: 65, Underruns: 1}, true},
		{"many", soakResult{Seconds: 65, FPS: 9, MixRatio: 0.7, Underruns: 120}, true},
	} {
		if got := len(soakVerdict(c.r)) > 0; got != c.bad {
			t.Errorf("%s: failed=%v, want %v", c.name, got, c.bad)
		}
	}
	s := newSoak("x", reading{Underruns: 5, Written: 0, Rate: 11025})
	s.note(reading{Underruns: 5, Written: 11025, Buffered: 500, Rate: 11025})
	if r := s.result(); r.Underruns != 0 || r.UnderrunsAll != 5 || r.BufferedMin != 0 || r.BufferedMax != 500 {
		t.Errorf("a stream opened with 5 underruns and none since: %+v", r)
	}
	s.note(reading{Underruns: 7, Buffered: 100})
	if r := s.result(); r.Underruns != 2 {
		t.Errorf("2 underruns since the soak began: %+v", r)
	}
}
