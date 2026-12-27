//go:build e2e

package e2e

import (
	"testing"

	"github.com/mxschmitt/playwright-go"
)

// dropName is a file name made of markup: it must be shown as text.
const dropName = `<img src=x onerror=window.__pwned=1>.yaml`

const dropJS = `(name) => {
	const dt = new DataTransfer();
	dt.items.add(new File(["name: demo\nservices:\n  web:\n    image: hello\n"], name));
	window.dispatchEvent(new DragEvent("drop", {dataTransfer: dt, bubbles: true, cancelable: true}));
}`

// refusalShown waits until the page shows, to the eye, a text naming the
// dropped file and saying why (want), and checks the name stayed text.
func refusalShown(t *testing.T, page playwright.Page, want string) {
	t.Helper()
	if _, err := page.WaitForFunction(`([name, want]) => {
		const s = document.body.innerText;
		return s.includes(name) && s.includes(want);
	}`, []string{dropName, want}, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(10000)}); err != nil {
		text, _ := page.Evaluate(`() => document.body.innerText.slice(0, 400) + " | last: " + window.__wctrComposeLast()`)
		t.Fatalf("no visible refusal saying %q: %v; page: %v", want, err, text)
	}
	if v, _ := page.Evaluate(`() => document.querySelectorAll("img").length === 0 && !window.__pwned`); v != true {
		t.Fatal("the file name was read as markup")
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

// TestComposeDropTerminal drops a compose file on the terminal-only page: it
// cannot be imported there, and the page says so.
func TestComposeDropTerminal(t *testing.T) {
	page := dropPage(t)
	if _, err := page.Goto(serve(t, true) + "?ui=terminal"); err != nil {
		t.Fatal(err)
	}
	if _, err := page.WaitForFunction(`() => !!(window.__playground && window.__playground.state.ready)`, nil, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(90000)}); err != nil {
		t.Fatalf("engine not ready: %v", err)
	}
	if _, err := page.Evaluate(dropJS, dropName); err != nil {
		t.Fatal(err)
	}
	refusalShown(t, page, "needs the dashboard")
	if err := page.Locator("#refusal button").Click(); err != nil {
		t.Fatal(err)
	}
	if v, err := page.Locator("#refusal").IsVisible(); err != nil || v {
		t.Fatalf("the refusal stayed after dismiss: %v %v", v, err)
	}
}

// TestComposeDropLoading drops a compose file while dashboard.wasm is still on
// its way: the page says so, and the line goes once an import succeeds.
func TestComposeDropLoading(t *testing.T) {
	page := dropPage(t)
	held := make(chan playwright.Route, 1)
	if err := page.Route("**/dashboard.wasm*", func(r playwright.Route) { held <- r }); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(serve(t, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Evaluate(dropJS, dropName); err != nil {
		t.Fatal(err)
	}
	refusalShown(t, page, "not ready")
	// Events, the held route among them, are delivered during a call, so the
	// drops above have delivered it.
	if err := (<-held).Continue(); err != nil {
		t.Fatal(err)
	}
	if _, err := page.WaitForFunction(`() => typeof window.__wctrComposeImport === "function" && window.__playground.state.ready`, nil, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(90000)}); err != nil {
		t.Fatalf("dashboard not ready: %v", err)
	}
	if _, err := page.Evaluate(dropJS, "compose.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := page.WaitForFunction(`() => window.__wctrComposeLast().startsWith("imported") && !document.body.innerText.includes("not ready")`, nil, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(30000)}); err != nil {
		v, _ := page.Evaluate(`() => window.__wctrComposeLast()`)
		t.Fatalf("%v; last %v", err, v)
	}
}
