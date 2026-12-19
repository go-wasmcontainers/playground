//go:build e2e

package e2e

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// controlScript runs in a blank page: a bare AudioWorklet that does nothing but
// report currentFrame (AudioWorkletGlobalScope), connected to the destination,
// with no game, no mixer and no WebGPU. The page stamps each report with
// performance.now() on arrival, so the lag is the page's clock against the
// frames the audio thread rendered: the runner's own drift, and its own gaps.
const controlScript = `async () => {
  window.__ctl = [];
  const ctx = new AudioContext();
  const src = 'registerProcessor("ctl", class extends AudioWorkletProcessor {' +
    'constructor(){super(); this.n=0;}' +
    'process(){ if ((this.n++ % 16) === 0) this.port.postMessage(currentFrame); return true; }});';
  await ctx.audioWorklet.addModule(URL.createObjectURL(new Blob([src], {type: 'text/javascript'})));
  const node = new AudioWorkletNode(ctx, 'ctl');
  node.port.onmessage = (e) => window.__ctl.push([performance.now(), e.data]);
  node.connect(ctx.destination);
  await ctx.resume();
  window.__ctlRate = ctx.sampleRate;
  window.__ctlState = ctx.state;
  return [ctx.sampleRate, ctx.state, ctx.baseLatency];
}`

// audioClockControl measures, in the same job on the same runner, what a
// worklet that does nothing loses against the page's clock over d. It asserts
// nothing yet: it is the control the pane's lost output is read against.
func audioClockControl(t *testing.T, browser playwright.Browser, d time.Duration) {
	t.Helper()
	page, err := browser.NewPage()
	if err != nil {
		t.Fatal(err)
	}
	defer page.Close()
	if err := page.SetContent(`<button id="go">go</button>`); err != nil {
		t.Fatal(err)
	}
	// A trusted click: the autoplay policy lets the context run after it.
	if err := page.Click("#go"); err != nil {
		t.Fatal(err)
	}
	v, err := page.Evaluate(controlScript)
	if err != nil {
		t.Logf("SOUND-CONTROL: the bare worklet did not start: %v", err)
		return
	}
	info, _ := v.([]interface{})
	time.Sleep(d)
	raw, err := page.Evaluate(`() => window.__ctl`)
	if err != nil {
		t.Logf("SOUND-CONTROL: reading the frames failed: %v", err)
		return
	}
	b, _ := json.Marshal(raw)
	var rows [][2]float64
	if json.Unmarshal(b, &rows) != nil || len(rows) < 2 {
		t.Logf("SOUND-CONTROL: %d reports from the bare worklet (context %v)", len(rows), info)
		return
	}
	rate, _ := info[0].(float64)
	if rate <= 0 {
		return
	}
	// Armed at the first report after the frame counter moved: both clocks run.
	var ss []lagSample
	var base [2]float64
	armed := false
	for i := 1; i < len(rows); i++ {
		if !armed && rows[i][1] != rows[i-1][1] && rows[i][0] > rows[i-1][0] {
			base, armed = rows[i], true
		}
		if armed {
			lag := (rows[i][0]-base[0])/1000*rate - (rows[i][1] - base[1])
			ss = append(ss, lagSample{T: rows[i][0] - base[0], Ms: lag / rate * 1000})
		}
	}
	t.Logf("SOUND-CONTROL %v: %d reports over %.0f s", info, len(rows), d.Seconds())
	t.Log(lagLine("bare worklet", summarizeLag(ss, 10)))
}
