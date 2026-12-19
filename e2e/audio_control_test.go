//go:build e2e

package e2e

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// controlScript runs in a page served from a potentially trustworthy origin
// (http://localhost, where audioWorklet exists): a bare AudioWorklet that does
// nothing but report currentFrame (AudioWorkletGlobalScope), connected to the
// destination, with no game, no mixer and no WebGPU. The page stamps each report
// with performance.now() and Date.now() on arrival, so the lag is the page's
// clock against the frames the audio thread rendered: the runner's own drift,
// and its own gaps.
const controlScript = `async () => {
  window.__ctl = [];
  const ctx = new AudioContext();
  const src = 'registerProcessor("ctl", class extends AudioWorkletProcessor {' +
    'constructor(){super(); this.n=0;}' +
    'process(){ if ((this.n++ % 16) === 0) this.port.postMessage(currentFrame); return true; }});';
  await ctx.audioWorklet.addModule(URL.createObjectURL(new Blob([src], {type: 'text/javascript'})));
  const node = new AudioWorkletNode(ctx, 'ctl');
  node.port.onmessage = (e) => window.__ctl.push([performance.now(), e.data, Date.now()]);
  node.connect(ctx.destination);
  await ctx.resume();
  return [ctx.sampleRate, ctx.state, ctx.baseLatency];
}`

// startAudioClockControl starts, in the same browser on the same runner, a
// worklet that does nothing, and returns the function that stops it and logs
// what it lost against the page's clock. It runs beside the pane's soak and
// asserts nothing: it is the control the pane's lost output is read against.
func startAudioClockControl(t *testing.T, browser playwright.Browser) (stop func()) {
	t.Helper()
	none := func() {}
	page, err := browser.NewPage()
	if err != nil {
		t.Logf("SOUND-CONTROL: no page: %v", err)
		return none
	}
	// http://localhost is a secure context; about:blank is not (no audioWorklet).
	if err := page.Route("**/ctl.html", func(r playwright.Route) {
		ct := "text/html"
		_ = r.Fulfill(playwright.RouteFulfillOptions{Body: `<button id="go">go</button>`, ContentType: &ct})
	}); err != nil {
		t.Logf("SOUND-CONTROL: route: %v", err)
		page.Close()
		return none
	}
	if _, err := page.Goto("http://localhost/ctl.html"); err != nil {
		t.Logf("SOUND-CONTROL: goto: %v", err)
		page.Close()
		return none
	}
	// A trusted click: the autoplay policy lets the context run after it.
	if err := page.Click("#go"); err != nil {
		t.Logf("SOUND-CONTROL: click: %v", err)
		page.Close()
		return none
	}
	v, err := page.Evaluate(controlScript)
	if err != nil {
		t.Logf("SOUND-CONTROL: the bare worklet did not start: %v", err)
		page.Close()
		return none
	}
	info, _ := v.([]interface{})
	return func() {
		defer page.Close()
		raw, err := page.Evaluate(`() => window.__ctl`)
		if err != nil {
			t.Logf("SOUND-CONTROL: reading the frames failed: %v", err)
			return
		}
		b, _ := json.Marshal(raw)
		var rows [][3]float64
		if json.Unmarshal(b, &rows) != nil || len(rows) < 2 || len(info) < 1 {
			t.Logf("SOUND-CONTROL: %d reports from the bare worklet (context %v)", len(rows), info)
			return
		}
		// playwright-go may decode a whole number as an int: read either.
		var rate float64
		switch n := info[0].(type) {
		case float64:
			rate = n
		case int:
			rate = float64(n)
		case int64:
			rate = float64(n)
		}
		if rate <= 0 {
			t.Logf("SOUND-CONTROL: no sample rate in %v (%T)", info, info[0])
			return
		}
		ss := controlSeries(rows, rate)
		t.Logf("SOUND-CONTROL %v: %d reports", info, len(rows))
		t.Log(lagLine("bare worklet", summarizeLag(ss, 10)))
		t.Logf("SOUND-CONTROL lost %.1f ms", controlLost(ss))
	}
}

// controlSeries arms at the first report after the frame counter moved (both
// clocks run) and returns the lag series from there.
func controlSeries(rows [][3]float64, rate float64) []lagSample {
	var ss []lagSample
	var base [3]float64
	armed := false
	for i := 1; i < len(rows); i++ {
		if !armed && rows[i][1] != rows[i-1][1] && rows[i][0] > rows[i-1][0] {
			base, armed = rows[i], true
		}
		if armed {
			lag := (rows[i][0]-base[0])/1000*rate - (rows[i][1] - base[1])
			ss = append(ss, lagSample{T: rows[i][0] - base[0], Wall: time.UnixMilli(int64(rows[i][2])), Ms: lag / rate * 1000})
		}
	}
	return ss
}

// controlLost is the largest rise of the lag above its running minimum: the
// same figure the soak calls lost output.
func controlLost(ss []lagSample) float64 {
	var lo, worst float64
	for _, p := range ss {
		lo = min(lo, p.Ms)
		worst = max(worst, p.Ms-lo)
	}
	return worst
}

func TestControlSeries(t *testing.T) {
	// 1 s of reports every 10 ms, the counter 20 ms behind from 500 ms on.
	var rows [][3]float64
	for ms := 0.0; ms <= 1000; ms += 10 {
		frames := ms * 48
		if ms >= 500 {
			frames -= 20 * 48
		}
		rows = append(rows, [3]float64{ms, frames, 1.7e12 + ms})
	}
	ss := controlSeries(rows, 48000)
	if got := controlLost(ss); got < 19 || got > 21 {
		t.Errorf("a 20 ms gap measured %.1f ms", got)
	}
	if st := summarizeLag(ss, 10).Steps; len(st) != 1 || st[0].Wall.IsZero() {
		t.Errorf("steps %v, want one with a wall time", st)
	}
}
