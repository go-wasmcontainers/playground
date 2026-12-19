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
}

func newSoak(lane string, r reading) *soundSoak {
	return &soundSoak{lane: lane, t0: time.Now(), first: r, last: r, minBuf: r.Buffered, maxBuf: r.Buffered}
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
	if r.Voices && r.CtxRate > 0 && s.first.Now > 0 && r.Now >= s.first.Now {
		// Both read in the page at one instant: the clock's frames since the first
		// reading, less the frames the worklet rendered (wrap-safe).
		lag := (r.Now-s.first.Now)/1000*r.CtxRate - float64(int32(r.Played-s.first.Played))
		s.minLag = min(s.minLag, lag)
		s.deficit = max(s.deficit, lag-s.minLag)
	}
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
	Starved       uint32  `json:"starved"`
	BadCommands   uint32  `json:"badCommands"`
	BaseLatencyMs float64 `json:"baseLatencyMs"`
	// Timeline is one point a second; Played over Written shows whether the
	// worklet consumed faster than the mixer wrote (a drift) or the mixer paused
	// (a slow tic).
	Timeline []soakPoint `json:"timeline"`
}

func (s *soundSoak) result() soakResult {
	secs := time.Since(s.t0).Seconds()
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
		}
	}
	for _, f := range s.fps {
		res.FPS += f / float64(len(s.fps))
	}
	return res
}

// soakVerdict names what a soak's numbers fail: the underruns the user hears on
// a ring stream; on a voices stream (whose underrun word is always 0) the output
// lost, and any growth of the mixer's starved and bad-command counters.
func soakVerdict(r soakResult) []string {
	var bad []string
	if r.Voices {
		if r.LostMs > lostOutputBoundMs {
			bad = append(bad, fmt.Sprintf("the worklet lost %.0f ms of output (bound %.0f ms) in %.0f s: it rendered fewer frames than the page's clock allows (at %.1f frames a second, the mixer filling %.3f of real time)",
				r.LostMs, lostOutputBoundMs, r.Seconds, r.FPS, r.MixRatio))
		}
		if r.Starved > 0 {
			bad = append(bad, fmt.Sprintf("the mixer starved %d times (its paint buffer lacked room)", r.Starved))
		}
		if r.BadCommands > 0 {
			bad = append(bad, fmt.Sprintf("the mixer refused %d bad commands", r.BadCommands))
		}
		return bad
	}
	if r.Underruns > 0 {
		bad = append(bad, fmt.Sprintf("the audio underran %d times in %.0f s (at %.1f frames a second, the mixer filling %.3f of real time, the ring holding %d to %d frames)",
			r.Underruns, r.Seconds, r.FPS, r.MixRatio, r.BufferedMin, r.BufferedMax))
	}
	return bad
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
func (s *soundSoak) finish(t *testing.T) {
	t.Helper()
	r := s.result()
	t.Log(soakLine(r))
	if path := os.Getenv("E2E_AUDIO_REPORT"); path != "" {
		if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			line, _ := json.Marshal(r)
			fmt.Fprintf(f, "%s\n", line)
			f.Close()
		}
	}
	for _, b := range soakVerdict(r) {
		t.Error(b)
	}
}

// soakLine is the "SOUND" line CI greps. A voices stream has no underrun count
// and no ring fill (both are n/a, not 0: 0 would read as a measurement).
func soakLine(r soakResult) string {
	if r.Voices {
		return fmt.Sprintf("SOUND %s: %.0f s, game %.1f fps, mixer %.3f of real time, underruns n/a, ring n/a, lost %.1f ms (bound %.0f), starved %d, bad commands %d, base latency %.1f ms",
			r.Lane, r.Seconds, r.FPS, r.MixRatio, r.LostMs, lostOutputBoundMs, r.Starved, r.BadCommands, r.BaseLatencyMs)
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
