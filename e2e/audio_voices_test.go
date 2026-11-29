//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// The voices stream (kind:"voices", the mixer that runs in the worklet), without
// a container: the test is the producer. It posts the open message the engine
// posts (engine audio/browser_js.go OpenVoices) with a control buffer and a bank
// of its own, loads one looped sine into the bank and starts it with one command
// (audioring voices.go: the bank table at word 0, the command ring at word 272),
// so the page's validation and the gains are exercised on every lane that runs
// TestAudio, not only on the macOS GPU lane that runs quake.
//
// The sizes are audioring's: VoicesSABBytes (17472) for the control buffer,
// MaxBankBytes (16 MiB) for the bank, and the mixer's fixed rate of 11025 Hz.
// internal/site TestVoicesConstants ties web/audio.js's copies to audioring.
const (
	voicesCtlBytes = 17472
	voicesMixRate  = 11025
)

// openVoices posts one open message from the page and returns how many streams
// the page holds afterwards (validation is synchronous: a refusal leaves none).
//
// growCtl and growBank make that buffer a growable SharedArrayBuffer of the right
// byteLength: the size check alone passes it, and a buffer that can grow breaks
// the processor's fixed-size mapping.
func (a audioTab) openVoices(stream, ctlBytes, mixRate int, play, growCtl, growBank bool) int {
	a.t.Helper()
	v := a.eval(fmt.Sprintf(`() => {
	  const sab = (n, grow) => grow ? new SharedArrayBuffer(n, { maxByteLength: n * 2 }) : new SharedArrayBuffer(n);
	  const ctl = sab(%d, %v), bank = sab(16 << 20, %v);
	  if (%v && ctl.byteLength >= 272 * 4 + 16) {
	    const t = new Int32Array(bank), s = new Int16Array(bank), n = 4096, off = 32768;
	    for (let i = 0; i < n; i++) s[(off >> 1) + i] = Math.round(8000 * Math.sin(2 * Math.PI * 440 * i / 11025));
	    t.set([1, 16, 11025, n, 0, off, n * 2, 0], 0); // ready, 16 bits, rate, samples, loop start, offset, bytes
	    const c = new Int32Array(ctl);
	    c.set([1 | (1 << 16), 0 | (1 << 16), 255 | (255 << 16), 0], 272); // START slot 0 gen 1, sample 0, looped, full volume
	    Atomics.store(c, 0, 1); // the command ring's write index
	  }
	  window.wctrAudio.onEngine({ op: "open", kind: "voices", stream: %d, container: "synth", mixRate: %d, aheadFrames: 1103, ctl, bank });
	  return window.__wctrAudio.stats().length;
	}`, ctlBytes, growCtl, growBank, play, stream, mixRate))
	return int(num(v))
}

func TestVoicesValidationAndMute(t *testing.T) {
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
	a := freshTab(t, browser, serve(t, true), "chromium/voices")

	// 1. The control buffer is exactly what the processor maps, the rate is the
	// worklet's. A short one made the processor's constructor throw RangeError:
	// a silent node holding one of the 8 stream slots, reported as attached.
	for _, c := range []struct {
		what         string
		ctl, mixRate int
		growCtl      bool
		growBank     bool
	}{
		{"the header-and-snapshot size (1088 bytes)", 1088, voicesMixRate, false, false},
		{"one word under the ring (17468 bytes)", voicesCtlBytes - 4, voicesMixRate, false, false},
		{"one word over the ring (17476 bytes)", voicesCtlBytes + 4, voicesMixRate, false, false},
		{"a rate the worklet does not mix at (22050 Hz)", voicesCtlBytes, 22050, false, false},
		{"a growable control buffer of the exact size", voicesCtlBytes, voicesMixRate, true, false},
		{"a growable bank of the exact size", voicesCtlBytes, voicesMixRate, false, true},
	} {
		if n := a.openVoices(1, c.ctl, c.mixRate, false, c.growCtl, c.growBank); n != 0 {
			t.Errorf("%s: the page took the stream (%d held), want a refusal", c.what, n)
		}
	}
	if n := a.openVoices(1, voicesCtlBytes, voicesMixRate, true, false, false); n != 1 {
		t.Fatalf("the exact control buffer at 11025 Hz: %d streams held, want 1", n)
	}
	a.click()
	a.until("the AudioContext did not run after a trusted click", `() => window.__wctrAudio.state() === "running"`, 5*time.Second)
	a.until("the voices node did not attach", `() => window.__wctrAudio.stats().some((s) => s.attached && s.voices)`, 30*time.Second)
	a.until("the mixer painted nothing", `() => window.__wctrAudio.stats().some((s) => s.painted > 0)`, 15*time.Second)

	// 2. Mute holds on the voices path: the level after the gains (out) follows
	// the container's and the page's mute while the tap before them (the stream's
	// own rmsDb) still hears the mixer. Were the node wired to the destination
	// bypassing the gains, out would stay loud and this would go red.
	out := func() float64 { return num(a.eval(`() => window.__wctrAudio.out().rmsDb`)) }
	until := func(what string, ok func(float64) bool) float64 {
		var db float64
		for i := 0; i < 100; i++ {
			if db = out(); ok(db) {
				return db
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: speakers at %.1f dBFS", what, db)
		return db
	}
	until("full volume", func(db float64) bool { return db > rmsFloorDb })
	setC := func(muted bool) {
		a.eval(fmt.Sprintf(`() => window.wctrAudio.setContainer("synth", 1, %v)`, muted))
	}
	setC(true)
	until("container mute", func(db float64) bool { return db < -60 })
	if tap := a.streams()[0]; tap.RmsDb < rmsFloorDb {
		t.Errorf("the pre-gain tap went quiet (%.1f dBFS) with the container muted: the mixer must keep running", tap.RmsDb)
	}
	setC(false)
	until("container unmute", func(db float64) bool { return db > rmsFloorDb })
	a.eval(`() => { document.getElementById("soundmute").click(); return true; }`)
	until("page mute", func(db float64) bool { return db < -60 })
	if tap := a.streams()[0]; tap.RmsDb < rmsFloorDb {
		t.Errorf("the pre-gain tap went quiet (%.1f dBFS) with the page muted", tap.RmsDb)
	}
}
