//go:build e2e

package e2e

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// dropName is a file name made of markup: it must be shown as text.
const dropName = `<img src=x onerror=window.__pwned=1>.yaml`

const dropJS = `(name) => {
	const dt = new DataTransfer();
	dt.items.add(new File(["name: demo\nservices:\n  web:\n    image: hello\n"], name));
	window.dispatchEvent(new DragEvent("drop", {dataTransfer: dt, bubbles: true, cancelable: true}));
}`

// dropManyJS drops one file over the limit on their number.
const dropManyJS = `() => {
	const dt = new DataTransfer();
	for (let i = 0; i < 65; i++) dt.items.add(new File(["x"], "f" + i + ".env"));
	window.dispatchEvent(new DragEvent("drop", {dataTransfer: dt, bubbles: true, cancelable: true}));
}`

// lineJS is the header's refusal as the eye gets it: empty when not shown.
const lineJS = `(() => { const e = document.getElementById("refusal"); return e && e.checkVisibility() ? e.textContent : ""; })()`

func waitJS(t *testing.T, page playwright.Page, what, expr string, arg any) {
	t.Helper()
	if _, err := page.WaitForFunction(expr, arg, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(90000)}); err != nil {
		v, _ := page.Evaluate(`() => JSON.stringify({line: ` + lineJS + `, last: window.__wctrComposeLast(), focus: document.activeElement.tagName + "#" + document.activeElement.id})`)
		t.Fatalf("%s: %v; %v", what, err, v)
	}
}

// waitLine waits until the header shows a refusal containing want.
func waitLine(t *testing.T, page playwright.Page, want string) {
	t.Helper()
	waitJS(t, page, "no visible refusal saying "+want, `(want) => `+lineJS+`.includes(want)`, want)
}

func waitNoLine(t *testing.T, page playwright.Page, what string) {
	t.Helper()
	waitJS(t, page, what, `() => `+lineJS+` === ""`, nil)
}

func drop(t *testing.T, page playwright.Page, name string) {
	t.Helper()
	if _, err := page.Evaluate(dropJS, name); err != nil {
		t.Fatal(err)
	}
}

func dropPage(t *testing.T) playwright.Page {
	t.Helper()
	pw, err := playwright.Run()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pw.Stop() })
	browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{Headless: playwright.Bool(true), Timeout: playwright.Float(180000)})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	t.Cleanup(func() { browser.Close() })
	// No service worker: the server isolates the page, and a route can hold a
	// request.
	ctx, err := browser.NewContext(playwright.BrowserNewContextOptions{ServiceWorkers: playwright.ServiceWorkerPolicyBlock, Viewport: &playwright.Size{Width: 1280, Height: 800}})
	if err != nil {
		t.Fatal(err)
	}
	page, err := ctx.NewPage()
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// terminalPage is the terminal-only page with its engine ready.
func terminalPage(t *testing.T) (playwright.Page, string) {
	t.Helper()
	page := dropPage(t)
	url := serve(t, true) + "?ui=terminal"
	if _, err := page.Goto(url); err != nil {
		t.Fatal(err)
	}
	waitJS(t, page, "engine ready", `() => !!(window.__playground && window.__playground.state.ready)`, nil)
	return page, url
}

const dashReadyJS = `() => !!window.__dashboard && window.__playground.state.dashboardReadyMs > 0`

// TestComposeDropTerminal drops a compose file on the terminal-only page: it
// cannot be imported there, and the page says so, keeping the name as text.
func TestComposeDropTerminal(t *testing.T) {
	page, _ := terminalPage(t)
	drop(t, page, dropName)
	waitLine(t, page, "needs the dashboard")
	waitLine(t, page, dropName)
	if v, _ := page.Evaluate(`() => document.querySelectorAll("img").length === 0 && !window.__pwned`); v != true {
		t.Fatal("the file name was read as markup")
	}
	if err := page.Locator("#refusal button").Click(); err != nil {
		t.Fatal(err)
	}
	waitNoLine(t, page, "the refusal stayed after dismiss")
	waitJS(t, page, "focus is not back on the terminal", `() => document.activeElement.classList.contains("xterm-helper-textarea")`, nil)
}

// TestComposeDropDashboard refuses a drop while the dashboard shows another
// view than Topology: the header says so, an export leaves the line, a real
// import removes it.
func TestComposeDropDashboard(t *testing.T) {
	page := dropPage(t)
	if _, err := page.Goto(serve(t, true)); err != nil {
		t.Fatal(err)
	}
	waitJS(t, page, "dashboard ready", dashReadyJS, nil)
	waitJS(t, page, "not on Containers", `() => JSON.parse(window.__dashboard.state()).View === "Containers"`, nil)
	if _, err := page.Evaluate(dropManyJS); err != nil {
		t.Fatal(err)
	}
	waitLine(t, page, "more than 64 files")
	// The header is back with the line: it no longer says the start goes on.
	waitJS(t, page, "stale status", `() => !document.getElementById("status").textContent.includes("starting")`, nil)
	if _, err := page.Evaluate(`async () => {
		window.__wctrComposeExport = async () => "services: {}\n";
		await window.__wctrCompose.export("demo");
	}`); err != nil {
		t.Fatal(err)
	}
	waitJS(t, page, "export", `() => window.__wctrComposeLast() === "exported demo.compose.yaml"`, nil)
	waitLine(t, page, "more than 64 files")
	// The keyboard dismisses it, and the dashboard has the keys again.
	if err := page.Keyboard().Press("Control+Shift+X"); err != nil {
		t.Fatal(err)
	}
	waitNoLine(t, page, "Ctrl+Shift+X did not dismiss")
	waitJS(t, page, "focus is not on the dashboard", `() => document.activeElement.id === "screen"`, nil)
	if _, err := page.Evaluate(dropManyJS); err != nil {
		t.Fatal(err)
	}
	waitLine(t, page, "more than 64 files")
	drop(t, page, "compose.yaml")
	waitNoLine(t, page, "the refusal stayed after an import")
}

// TestComposeDropLoading drops a compose file while dashboard.wasm is still on
// its way: the page says so, and the line goes when the dashboard is ready.
func TestComposeDropLoading(t *testing.T) {
	page := dropPage(t)
	held := make(chan playwright.Route, 1)
	if err := page.Route("**/dashboard.wasm*", func(r playwright.Route) { held <- r }); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(serve(t, true)); err != nil {
		t.Fatal(err)
	}
	drop(t, page, "compose.yaml")
	waitLine(t, page, "not ready")
	// Events, the held route among them, are delivered during a call, so the
	// calls above have delivered it.
	if err := (<-held).Continue(); err != nil {
		t.Fatal(err)
	}
	waitJS(t, page, "dashboard ready", dashReadyJS, nil)
	waitNoLine(t, page, "the refusal stayed over the ready dashboard")
}

// TestComposeDropFailed drops a compose file on a page whose dashboard does not
// load, before and after that is known: it never asks to drop again.
func TestComposeDropFailed(t *testing.T) {
	page := dropPage(t)
	held := make(chan playwright.Route, 1)
	if err := page.Route("**/dashboard.wasm*", func(r playwright.Route) { held <- r }); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(serve(t, true)); err != nil {
		t.Fatal(err)
	}
	drop(t, page, "compose.yaml")
	waitLine(t, page, "not ready")
	if err := (<-held).Abort(); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"replaced", "dropped after"} {
		if when == "dropped after" {
			drop(t, page, "later.yaml")
			waitLine(t, page, "later.yaml")
		}
		waitLine(t, page, "failed to load")
		v, err := page.Evaluate(`() => ` + lineJS)
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := v.(string); strings.Contains(s, "Drop again") {
			t.Fatalf("%s: %q", when, s)
		}
	}
}

// fitsJS: the terminal ends inside the window.
const fitsJS = `() => document.querySelector(".xterm-screen").getBoundingClientRect().bottom <= window.innerHeight`

// TestComposeDropRefit refits the terminal when a header line comes and goes:
// the refusal, and the notice another tab's session gets.
func TestComposeDropRefit(t *testing.T) {
	page, url := terminalPage(t)
	rowsJS := `() => document.querySelectorAll(".xterm-rows > div").length`
	for _, width := range []int{1280, 390} {
		if err := page.SetViewportSize(width, 800); err != nil {
			t.Fatal(err)
		}
		waitJS(t, page, "terminal does not fit", fitsJS, nil)
		drop(t, page, "compose.yaml")
		waitLine(t, page, "needs the dashboard")
		waitJS(t, page, "terminal pushed out by the refusal", fitsJS, nil)
		shown, err := page.Evaluate(rowsJS)
		if err != nil {
			t.Fatal(err)
		}
		if err := page.Locator("#refusal button").Click(); err != nil {
			t.Fatal(err)
		}
		waitJS(t, page, "terminal did not take the room back", `(n) => document.querySelectorAll(".xterm-rows > div").length > n`, shown)
	}
	other, err := page.Context().NewPage()
	if err != nil {
		t.Fatal(err)
	}
	if err := other.SetViewportSize(390, 800); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Goto(url); err != nil {
		t.Fatal(err)
	}
	waitJS(t, other, "no notice", `() => document.getElementById("notice").checkVisibility()`, nil)
	waitJS(t, other, "terminal pushed out by the notice", fitsJS, nil)
}

// TestComposeDropKeyboard dismisses the refusal from the terminal by the key
// its button names; the terminal keeps the focus and the shell its keys.
func TestComposeDropKeyboard(t *testing.T) {
	page, _ := terminalPage(t)
	drop(t, page, "compose.yaml")
	waitLine(t, page, "Ctrl+Shift+X")
	// The live region is there all along, and only its text changes.
	waitJS(t, page, "not announced", `() => { const a = document.getElementById("announce"); return a.getAttribute("role") === "status" && a.textContent.includes("needs the dashboard"); }`, nil)
	for _, key := range []string{"Control+Shift+X", "e", "c", "h", "o", "Space", "o", "k", "Enter"} {
		if err := page.Keyboard().Press(key); err != nil {
			t.Fatal(err)
		}
	}
	waitNoLine(t, page, "Ctrl+Shift+X did not dismiss")
	waitJS(t, page, "the announcement stayed", `() => document.getElementById("announce").checkVisibility() && document.getElementById("announce").textContent === ""`, nil)
	if _, err := page.WaitForFunction(`() => window.__playground.text().includes("echo ok")`, nil, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(30000)}); err != nil {
		v, _ := page.Evaluate(`() => window.__playground.text()`)
		t.Fatalf("the shell lost keys: %v; terminal: %q", err, v)
	}
}

// TestComposeDropBidi drops a file whose name reorders text: the name is
// isolated, in both refusals that quote it.
func TestComposeDropBidi(t *testing.T) {
	page, _ := terminalPage(t)
	const name = "a\u202e\u2069exe.yaml"
	const want = "\u2068aexe.yaml\u2069"
	drop(t, page, name)
	waitLine(t, page, want)
	// The over-size refusal, which only a dashboard can reach.
	if _, err := page.Evaluate(`(name) => {
		window.__wctrComposeImport = async () => "";
		const dt = new DataTransfer();
		dt.items.add(new File([new Uint8Array((4 << 20) + 1)], name));
		window.dispatchEvent(new DragEvent("drop", {dataTransfer: dt, bubbles: true, cancelable: true}));
	}`, name); err != nil {
		t.Fatal(err)
	}
	waitLine(t, page, want+" is over")
}

// fakeImportJS stands for the dashboard's side on the terminal-only page.
const fakeImportJS = `() => { window.__wctrComposeImport = async () => ""; }`

func eval(t *testing.T, page playwright.Page, expr string) any {
	t.Helper()
	v, err := page.Evaluate(expr)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestComposeDropUnreadable drops what cannot be read (a folder, a file the
// browser may not open), then makes the Go side throw: both are refused aloud.
func TestComposeDropUnreadable(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, fakeImportJS)
	eval(t, page, `() => { window.__text = File.prototype.text; File.prototype.text = () => Promise.reject(new DOMException("gone", "NotFoundError")); }`)
	drop(t, page, "folder")
	// An unreadable file is no folder: the words hold for both.
	waitLine(t, page, "\u2068folder\u2069 could not be read (a folder, or a file the browser may not read)")
	eval(t, page, `() => { File.prototype.text = window.__text; window.__wctrComposeImport = () => { throw new Error("boom"); }; }`)
	drop(t, page, "compose.yaml")
	waitLine(t, page, "import: failed: boom")
}

// TestComposeDropSlow finishes an import after a later drop was refused: the
// refusal stays.
func TestComposeDropSlow(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, `() => { window.__wctrComposeImport = () => new Promise((r) => { window.__release = r; }); }`)
	drop(t, page, "compose.yaml")
	waitJS(t, page, "import not started", `() => !!window.__release`, nil)
	eval(t, page, dropManyJS)
	waitLine(t, page, "more than 64 files")
	eval(t, page, `() => window.__release("")`)
	waitJS(t, page, "import not finished", `() => window.__wctrComposeLast() === "imported 1 file(s)"`, nil)
	waitLine(t, page, "more than 64 files")
}

// TestComposeDropCancel answers no to the replace question: that is not a
// refusal to keep on screen.
func TestComposeDropCancel(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, fakeImportJS)
	eval(t, page, `() => { window.__wctrComposeHas = () => true; window.confirm = () => false; }`)
	drop(t, page, "compose.yaml")
	waitJS(t, page, "not cancelled", `() => window.__wctrComposeLast().includes("cancelled")`, nil)
	if v := eval(t, page, `() => `+lineJS); v != "" {
		t.Fatalf("a cancel left %q", v)
	}
}

// TestComposeDropRepeat holds the dismissing key: its repeats do not reach the
// page's terminal, and the next press does.
func TestComposeDropRepeat(t *testing.T) {
	page, _ := terminalPage(t)
	drop(t, page, "compose.yaml")
	waitLine(t, page, "needs the dashboard")
	eval(t, page, `() => { window.__seen = []; document.addEventListener("keydown", (e) => { if (e.code === "KeyX") window.__seen.push(e.repeat); }, true); }`)
	k := page.Keyboard()
	for _, key := range []string{"Control", "Shift", "X", "X"} {
		if err := k.Down(key); err != nil {
			t.Fatal(err)
		}
	}
	waitNoLine(t, page, "Ctrl+Shift+X did not dismiss")
	if v := eval(t, page, `() => window.__seen.join()`); v != "" {
		t.Fatalf("the held key reached the page: repeat=%v", v)
	}
	if err := k.Up("X"); err != nil {
		t.Fatal(err)
	}
	if err := k.Press("X"); err != nil {
		t.Fatal(err)
	}
	if v := eval(t, page, `() => window.__seen.join()`); v != "false" {
		t.Fatalf("the next press: %v", v)
	}
}

// keyJS sends Ctrl+Shift with the key in the X position, as a layout names it.
const keyJS = `(key) => document.activeElement.dispatchEvent(new KeyboardEvent("keydown",
	{key, code: "KeyX", ctrlKey: true, shiftKey: true, bubbles: true, cancelable: true}))`

// TestComposeDropLayout dismisses on a non-Latin layout by the key's position,
// and leaves a Latin layout its own letter there.
func TestComposeDropLayout(t *testing.T) {
	page, _ := terminalPage(t)
	drop(t, page, "compose.yaml")
	waitLine(t, page, "needs the dashboard")
	if _, err := page.Evaluate(keyJS, "Q"); err != nil {
		t.Fatal(err)
	}
	waitLine(t, page, "needs the dashboard")
	if _, err := page.Evaluate(keyJS, "Ч"); err != nil {
		t.Fatal(err)
	}
	if v := eval(t, page, `() => `+lineJS); v != "" {
		t.Fatalf("not dismissed: %q", v)
	}
}

// loadingPage is the dashboard page with dashboard.wasm held on its way.
func loadingPage(t *testing.T) (playwright.Page, chan playwright.Route) {
	t.Helper()
	page := dropPage(t)
	held := make(chan playwright.Route, 1)
	if err := page.Route("**/dashboard.wasm*", func(r playwright.Route) { held <- r }); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(serve(t, true)); err != nil {
		t.Fatal(err)
	}
	return page, held
}

// dashboardJS says what app.js says of the dashboard.
const dashboardJS = `(s) => { window.__wctrDashboard = s; window.dispatchEvent(new Event("wctr-dashboard")); }`

// TestComposeDropRecovered has a dashboard that fails and later runs (another
// engine): no refusal about its state stays.
func TestComposeDropRecovered(t *testing.T) {
	page, _ := loadingPage(t)
	say := func(s string) {
		t.Helper()
		if _, err := page.Evaluate(dashboardJS, s); err != nil {
			t.Fatal(err)
		}
	}
	drop(t, page, "compose.yaml")
	waitLine(t, page, "not ready")
	say("failed")
	waitLine(t, page, "failed to load")
	say("ready")
	waitNoLine(t, page, "the failure stayed over the ready dashboard")
	say("failed")
	drop(t, page, "later.yaml")
	waitLine(t, page, "failed to load")
	say("ready")
	waitNoLine(t, page, "a drop refused as failed stayed over the ready dashboard")
}

// TestComposeDropDismissed dismisses the line while the dashboard loads: its
// failure does not bring it back.
func TestComposeDropDismissed(t *testing.T) {
	page, held := loadingPage(t)
	drop(t, page, "compose.yaml")
	waitLine(t, page, "not ready")
	if err := page.Locator("#refusal button").Click(); err != nil {
		t.Fatal(err)
	}
	waitNoLine(t, page, "not dismissed")
	if err := (<-held).Abort(); err != nil {
		t.Fatal(err)
	}
	waitJS(t, page, "no failure", `() => window.__wctrDashboard === "failed"`, nil)
	if v := eval(t, page, `() => `+lineJS); v != "" {
		t.Fatalf("the dismissed line came back: %q", v)
	}
}

// TestComposeDropEarlyFailure fails dashboard.wasm while the engine is still on
// its way: the failure is known at once.
func TestComposeDropEarlyFailure(t *testing.T) {
	page := dropPage(t)
	if err := page.Context().Route("**/engine.wasm*", func(playwright.Route) {}); err != nil {
		t.Fatal(err)
	}
	if err := page.Route("**/dashboard.wasm*", func(r playwright.Route) { r.Abort() }); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(serve(t, true)); err != nil {
		t.Fatal(err)
	}
	waitJS(t, page, "failure not known", `() => window.__wctrDashboard === "failed"`, nil)
	drop(t, page, "compose.yaml")
	waitLine(t, page, "failed to load")
}

// TestComposeDropKeyless sends a keydown without a key, as an autofill does:
// the page's handler does not throw, with the line shown or not.
func TestComposeDropKeyless(t *testing.T) {
	page, _ := terminalPage(t)
	const keyless = `() => {
		let errors = 0;
		const count = () => errors++;
		window.addEventListener("error", count);
		window.dispatchEvent(new Event("keydown"));
		window.removeEventListener("error", count);
		return errors === 0;
	}`
	if eval(t, page, keyless) != true {
		t.Fatal("a keydown without a key threw")
	}
	drop(t, page, "compose.yaml")
	waitLine(t, page, "needs the dashboard")
	if eval(t, page, keyless) != true {
		t.Fatal("a keydown without a key threw under a refusal")
	}
	waitLine(t, page, "needs the dashboard")
}

// TestComposeDropRepeatElsewhere holds the dismissing key on a layout with x in
// another place (Dvorak): its repeats are swallowed there too.
func TestComposeDropRepeatElsewhere(t *testing.T) {
	page, _ := terminalPage(t)
	drop(t, page, "compose.yaml")
	waitLine(t, page, "needs the dashboard")
	// true: the page let the key through.
	const key = `(repeat) => document.activeElement.dispatchEvent(new KeyboardEvent("keydown",
		{key: "X", code: "KeyB", ctrlKey: true, shiftKey: true, repeat, bubbles: true, cancelable: true}))`
	for i, repeat := range []bool{false, true, true, false} {
		v, err := page.Evaluate(key, repeat)
		if err != nil {
			t.Fatal(err)
		}
		if through := i == 3; v != through {
			t.Fatalf("press %d (repeat=%v): through=%v, want %v", i, repeat, v, through)
		}
	}
}

// TestComposeDropFailedAgain says "failed" twice: the line stays as it is, with
// the focus on its button, and is not announced again.
func TestComposeDropFailedAgain(t *testing.T) {
	page, _ := loadingPage(t)
	drop(t, page, "compose.yaml")
	waitLine(t, page, "not ready")
	eval(t, page, `() => (`+dashboardJS+`)("failed")`)
	waitLine(t, page, "failed to load")
	eval(t, page, `() => {
		window.__button = document.querySelector("#refusal button");
		window.__button.focus();
		window.__n = 0;
		window.__said = new MutationObserver((r) => { window.__n += r.length; });
		window.__said.observe(document.getElementById("announce"), {childList: true, characterData: true, subtree: true});
	}`)
	eval(t, page, `() => (`+dashboardJS+`)("failed")`)
	if eval(t, page, `() => document.activeElement === window.__button`) != true {
		t.Fatal("the line was rebuilt: its button lost the focus")
	}
	if n := eval(t, page, `() => window.__n`); n != 0 {
		t.Fatalf("announced again: %v", n)
	}
	eval(t, page, `() => (`+dashboardJS+`)("ready")`)
	waitNoLine(t, page, "the failure stayed over the ready dashboard")
}

// TestComposeDropEngineFatal fails the engine after the dashboard's start began
// and before it is ready: the line says the dashboard failed.
func TestComposeDropEngineFatal(t *testing.T) {
	for _, c := range []struct{ name, event string }{
		{"message", `new MessageEvent("message", {data: {t: "fatal", message: "boom"}})`},
		{"error", `new ErrorEvent("error", {message: "boom"})`},
	} {
		t.Run(c.name, func(t *testing.T) {
			page := dropPage(t)
			// The workers, to speak for the engine's.
			if err := page.AddInitScript(playwright.Script{Content: playwright.String(`window.__workers = [];
				window.Worker = class extends Worker { constructor(...a) { super(...a); window.__workers.push(this); } };`)}); err != nil {
				t.Fatal(err)
			}
			if err := page.Route("**/dashboard.wasm*", func(playwright.Route) {}); err != nil {
				t.Fatal(err)
			}
			if _, err := page.Goto(serve(t, true)); err != nil {
				t.Fatal(err)
			}
			waitJS(t, page, "dashboard not starting", `() => !!(window.__playground && window.__playground.state.dashboard)`, nil)
			drop(t, page, "compose.yaml")
			waitLine(t, page, "not ready")
			eval(t, page, `() => { window.__workers[0].dispatchEvent(`+c.event+`); }`)
			if s, _ := eval(t, page, `() => `+lineJS).(string); !strings.Contains(s, "the dashboard failed") {
				t.Fatalf("after an engine %s: %q", c.name, s)
			}
		})
	}
}

// TestComposeDropFatalOutlasts fails the engine while the dashboard loads: the
// dashboard finishing its start does not take "failed" back, and a drop is
// still refused. A fatal of the GPU host alone is not one of the dashboard.
func TestComposeDropFatalOutlasts(t *testing.T) {
	for _, c := range []struct {
		name, worker, want string
	}{
		{"engine", "window.__workers[0]", "failed"},
		{"gpu host", "window.__wctrGpuHost", "ready"},
	} {
		t.Run(c.name, func(t *testing.T) {
			page := dropPage(t)
			if err := page.AddInitScript(playwright.Script{Content: playwright.String(`window.__workers = [];
				window.Worker = class extends Worker { constructor(...a) { super(...a); window.__workers.push(this); } };`)}); err != nil {
				t.Fatal(err)
			}
			held := make(chan playwright.Route, 1)
			if err := page.Route("**/dashboard.wasm*", func(r playwright.Route) { held <- r }); err != nil {
				t.Fatal(err)
			}
			if _, err := page.Goto(serve(t, true)); err != nil {
				t.Fatal(err)
			}
			waitJS(t, page, "dashboard not starting", `() => !!(window.__playground && window.__playground.state.dashboard)`, nil)
			drop(t, page, "compose.yaml")
			waitLine(t, page, "not ready")
			eval(t, page, `() => { `+c.worker+`.dispatchEvent(new MessageEvent("message", {data: {t: "fatal", message: "boom"}})); }`)
			select {
			case r := <-held:
				// Route calls are served while the page is polled.
				if err := r.Continue(); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("dashboard.wasm not asked for")
			}
			waitJS(t, page, "dashboard not started", `() => window.__playground.state.dashboardReadyMs > 0`, nil)
			if s := eval(t, page, `() => window.__wctrDashboard`); s != c.want {
				t.Fatalf("dashboard %v, want %s", s, c.want)
			}
			if c.want != "failed" {
				waitNoLine(t, page, "a line over the ready dashboard")
				return
			}
			drop(t, page, "compose.yaml")
			waitJS(t, page, "not refused", `() => window.__wctrComposeLast().includes("the dashboard failed")`, nil)
			waitLine(t, page, "the dashboard failed")
		})
	}
}

// slowJS holds the reading of old.yaml until __read() and records what each
// import was given.
const slowJS = `() => {
	const text = File.prototype.text;
	File.prototype.text = function () {
		if (this.name !== "old.yaml") return text.call(this);
		return new Promise((r) => { window.__read = () => r("services: {}\n"); });
	};
	window.__imported = [];
	window.__wctrComposeImport = async (names) => { window.__imported.push(names.join()); return ""; };
}`

// TestComposeDropLatest drops more files while the first is still read: they
// reach Go in the order dropped, an unreadable one in between included, so the
// latest drop is the one that stays.
func TestComposeDropLatest(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, slowJS)
	eval(t, page, `() => { const text = File.prototype.text; File.prototype.text = function () {
		return this.name === "bad.yaml" ? Promise.reject(new Error("no")) : text.call(this); }; }`)
	drop(t, page, "old.yaml")
	waitJS(t, page, "not reading", `() => !!window.__read`, nil)
	drop(t, page, "bad.yaml")
	waitLine(t, page, "could not be read")
	drop(t, page, "new.yaml")
	eval(t, page, `() => new Promise((r) => setTimeout(r, 100))`)
	eval(t, page, `() => window.__read()`)
	waitJS(t, page, "both not imported in order", `() => window.__imported.join(" ") === "old.yaml new.yaml"`, nil)
}

// TestComposeDropLatestRefused drops a refused set while the first is still
// read: it replaces nothing, and the first is imported.
func TestComposeDropLatestRefused(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, slowJS)
	drop(t, page, "old.yaml")
	waitJS(t, page, "not reading", `() => !!window.__read`, nil)
	eval(t, page, dropManyJS)
	waitLine(t, page, "more than 64 files")
	eval(t, page, `() => window.__read()`)
	waitJS(t, page, "old not imported", `() => window.__imported.join() === "old.yaml"`, nil)
	waitLine(t, page, "more than 64 files")
}

// TestComposeDropLatestThrows drops, while the first is still read, a file the
// import call throws on: the first is still imported.
func TestComposeDropLatestThrows(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, slowJS)
	eval(t, page, `() => { const f = window.__wctrComposeImport; window.__wctrComposeImport = (names, texts) => {
		if (names[0] === "new.yaml") throw new Error("boom");
		return f(names, texts); }; }`)
	drop(t, page, "old.yaml")
	waitJS(t, page, "not reading", `() => !!window.__read`, nil)
	drop(t, page, "new.yaml")
	eval(t, page, `() => window.__read()`)
	waitLine(t, page, "boom")
	waitJS(t, page, "old not imported", `() => window.__imported.join() === "old.yaml"`, nil)
}

// TestComposeDropRefusedByGo drops, while the first file is still read, a name
// Go itself refuses: the first is imported and held.
func TestComposeDropRefusedByGo(t *testing.T) {
	page := dropPage(t)
	if _, err := page.Goto(serve(t, true)); err != nil {
		t.Fatal(err)
	}
	waitJS(t, page, "dashboard not ready", dashReadyJS, nil)
	eval(t, page, `() => { const text = File.prototype.text; File.prototype.text = function () {
		if (this.name !== "compose.yaml") return text.call(this);
		return new Promise((r) => { window.__read = () => r("services:\n  a:\n    image: alpine\n"); }); }; }`)
	drop(t, page, "compose.yaml")
	waitJS(t, page, "not reading", `() => !!window.__read`, nil)
	drop(t, page, "compose (1).yaml")
	eval(t, page, `() => new Promise((r) => setTimeout(r, 100))`)
	eval(t, page, `() => window.__read()`)
	waitLine(t, page, "(1)")
	waitJS(t, page, "the first is not held", `() => window.__wctrComposeHas()`, nil)
}

// TestComposeDropWaits says, while a drop waits behind an earlier read, that
// it does, and takes the line away once it has gone through.
func TestComposeDropWaits(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, slowJS)
	drop(t, page, "old.yaml")
	waitJS(t, page, "not reading", `() => !!window.__read`, nil)
	drop(t, page, "new.yaml")
	waitLine(t, page, "earlier drop")
	eval(t, page, `() => window.__read()`)
	waitJS(t, page, "both not imported", `() => window.__imported.join(" ") === "old.yaml new.yaml"`, nil)
	waitNoLine(t, page, "the wait outlived the import")
}

// TestComposeDropEarlierRefused has Go refuse the earlier of two drops: the
// later, successful one takes that refusal off the header.
func TestComposeDropEarlierRefused(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, slowJS)
	eval(t, page, `() => { const f = window.__wctrComposeImport; window.__wctrComposeImport = async (names, texts) => {
		await f(names, texts); return names[0] === "old.yaml" ? "old refused" : ""; }; }`)
	drop(t, page, "old.yaml")
	waitJS(t, page, "not reading", `() => !!window.__read`, nil)
	drop(t, page, "new.yaml")
	eval(t, page, `() => window.__read()`)
	waitJS(t, page, "new not imported", `() => window.__wctrComposeLast() === "imported 1 file(s)"`, nil)
	waitNoLine(t, page, "the earlier refusal outlived the later import")
}

// TestComposeDropTakeover fails an engine before it is ready, takes its lock
// and takes it back ("Use it here"): the new engine clears the old one's
// failure, not a failure of dashboard.wasm itself.
func TestComposeDropTakeover(t *testing.T) {
	for _, c := range []struct {
		name     string
		lostWasm bool
	}{{"engine failed", false}, {"dashboard failed to load", true}} {
		t.Run(c.name, func(t *testing.T) {
			page := dropPage(t)
			if err := page.AddInitScript(playwright.Script{Content: playwright.String(`window.__workers = [];
				window.Worker = class extends Worker { constructor(...a) { super(...a); window.__workers.push(this); } };`)}); err != nil {
				t.Fatal(err)
			}
			// The first engine never loads; the one after the takeover does,
			// once let through.
			held := make(chan playwright.Route, 8)
			var again atomic.Bool
			if err := page.Route("**/engine.wasm*", func(r playwright.Route) {
				if again.Load() {
					held <- r
				}
			}); err != nil {
				t.Fatal(err)
			}
			if c.lostWasm {
				if err := page.Route("**/dashboard.wasm*", func(r playwright.Route) { r.Abort() }); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := page.Goto(serve(t, true)); err != nil {
				t.Fatal(err)
			}
			waitJS(t, page, "no engine", `() => window.__workers.length >= 2`, nil)
			eval(t, page, `() => { window.__workers[0].dispatchEvent(new MessageEvent("message", {data: {t: "fatal", message: "boom"}})); }`)
			waitJS(t, page, "failure not known", `() => window.__wctrDashboard === "failed"`, nil)
			again.Store(true)
			eval(t, page, `() => { navigator.locks.request("wctr-engine", {steal: true}, async () => {}); }`)
			if err := page.GetByRole("button", playwright.PageGetByRoleOptions{Name: "Use it here"}).Click(); err != nil {
				t.Fatal(err)
			}
			waitJS(t, page, "no second engine", `() => window.__workers.length >= 4`, nil)
			drop(t, page, "compose.yaml")
			want := "not ready"
			if c.lostWasm {
				want = "failed to load"
			}
			waitLine(t, page, want)
			if c.lostWasm {
				return
			}
			// Route calls are served while the page is polled.
			deadline := time.Now().Add(time.Minute)
			for eval(t, page, `() => window.__playground.state.dashboardReadyMs > 0`) != true {
				select {
				case r := <-held:
					r.Continue() // an error is a request of a gone worker
				case <-time.After(100 * time.Millisecond):
				}
				if time.Now().After(deadline) {
					t.Fatal("the dashboard did not start after the takeover")
				}
			}
			waitNoLine(t, page, "a line over the ready dashboard")
			drop(t, page, "compose.yaml")
			waitJS(t, page, "not imported", `() => window.__wctrComposeLast() === "imported 1 file(s)"`, nil)
		})
	}
}

// TestComposeDropRefusedBeforeWaiting holds two reads and refuses a third
// drop: the second, read and waiting for the first, leaves the refusal up.
func TestComposeDropRefusedBeforeWaiting(t *testing.T) {
	page, _ := terminalPage(t)
	eval(t, page, slowJS)
	eval(t, page, `() => { const text = File.prototype.text; File.prototype.text = function () {
		if (this.name !== "two.yaml") return text.call(this);
		return new Promise((r) => { window.__read2 = () => r("services: {}\n"); }); }; }`)
	drop(t, page, "old.yaml")
	waitJS(t, page, "not reading", `() => !!window.__read`, nil)
	drop(t, page, "two.yaml")
	waitJS(t, page, "second not reading", `() => !!window.__read2`, nil)
	eval(t, page, dropManyJS)
	waitLine(t, page, "more than 64 files")
	eval(t, page, `() => { window.__read2(); return new Promise((r) => setTimeout(r, 100)); }`)
	waitLine(t, page, "more than 64 files")
	eval(t, page, `() => window.__read()`)
	waitJS(t, page, "both not imported", `() => window.__imported.join(" ") === "old.yaml two.yaml"`, nil)
	waitLine(t, page, "more than 64 files")
}

// TestComposeDropStoppedHost takes the playground away and back while its
// engines load: the stopped GPU host then failing to load does not mark the new
// engine failed.
func TestComposeDropStoppedHost(t *testing.T) {
	page := dropPage(t)
	held := make(chan playwright.Route, 8)
	if err := page.Route("**/engine.wasm*", func(r playwright.Route) { held <- r }); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(serve(t, true) + "?ui=terminal"); err != nil {
		t.Fatal(err)
	}
	// Route calls are served while the page is polled.
	pair := func() [2]playwright.Route {
		for i := 0; len(held) < 2; i++ {
			if i == 600 {
				t.Fatalf("engine.wasm asked for %d time(s), want 2", len(held))
			}
			eval(t, page, `() => new Promise((r) => setTimeout(r, 100))`)
		}
		return [2]playwright.Route{<-held, <-held}
	}
	old := pair()
	eval(t, page, `() => { navigator.locks.request("wctr-engine", {steal: true}, async () => {}); }`)
	if err := page.GetByRole("button", playwright.PageGetByRoleOptions{Name: "Use it here"}).Click(); err != nil {
		t.Fatal(err)
	}
	for _, r := range pair() {
		if err := r.Continue(); err != nil {
			t.Fatal(err)
		}
	}
	waitJS(t, page, "new engine not ready", `() => window.__playground.state.ready`, nil)
	for _, r := range old {
		r.Abort() // the worker that asked may be gone
	}
	eval(t, page, `() => new Promise((r) => setTimeout(r, 2000))`)
	if s := eval(t, page, `() => window.__wctrDashboard || ""`); s == "failed" {
		t.Fatal("a stopped worker marked the new engine failed")
	}
}
