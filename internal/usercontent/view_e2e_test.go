//go:build e2e

package usercontent

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// oldShell stands for a shell of a build older than the handshake: it says
// ready by itself, to the playground's origin, and ignores hello. It needs no
// service worker, so the view tab is driven in every browser.
const oldShell = `<!doctype html><script>
window.got = [];
window.addEventListener("message", (e) => { window.got.push(e.data.t); });
parent.postMessage({ t: "ready", sid: new URLSearchParams(location.search).get("s") }, %q);
</script><body></body>`

// recorder is some other page of the usercontent origin: it keeps what it is
// sent.
const recorder = `<!doctype html><script>
window.got = [];
window.addEventListener("message", (e) => { window.got.push(e.data.t); });
</script><body></body>`

// TestViewTab drives the playground's view tab (web/view.html) as it is
// served. E2E_BROWSERS names the browsers (default chromium).
//
//	go test -tags e2e -run TestViewTab ./internal/usercontent/
func TestViewTab(t *testing.T) {
	ucMux, views, strangers := http.NewServeMux(), http.NewServeMux(), http.NewServeMux()
	uc := "http://localhost:" + listen(t, ucMux)
	play := "http://127.0.0.1:" + listen(t, views)
	stranger := "http://127.0.0.1:" + listen(t, strangers)
	views.Handle("/", http.FileServer(http.Dir("../../web")))
	page := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, body)
		}
	}
	ucMux.HandleFunc("/shell.html", page(fmt.Sprintf(oldShell, play)))
	ucMux.HandleFunc("/record", page(recorder))
	view := play + "/view.html?s=" + sid + "&p=8080&uc=" + url.QueryEscape(uc) + "#" + nonce
	strangers.HandleFunc("/frame", page(`<!doctype html><iframe src="`+view+`"></iframe>`))

	pw, err := playwright.Run(&playwright.RunOptions{SkipInstallBrowsers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pw.Stop()

	// until polls: the view's CSP refuses the eval of WaitForFunction.
	until := func(t *testing.T, what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("never: %s", what)
			}
		}
	}
	frame := func(p playwright.Page, part string) playwright.Frame {
		for _, f := range p.Frames() {
			if strings.Contains(f.URL(), part) {
				return f
			}
		}
		return nil
	}
	is := func(f playwright.Frame, expr string) bool {
		if f == nil {
			return false
		}
		v, err := f.Evaluate(expr)
		return err == nil && v == true
	}

	browsers := strings.Fields(os.Getenv("E2E_BROWSERS"))
	if len(browsers) == 0 {
		browsers = []string{"chromium"}
	}
	for _, name := range browsers {
		bt := map[string]playwright.BrowserType{"chromium": pw.Chromium, "firefox": pw.Firefox}[name]
		if bt == nil {
			t.Fatalf("E2E_BROWSERS: unknown browser %q", name)
		}
		b, err := bt.Launch()
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		open := func(t *testing.T, u string) playwright.Page {
			ctx, err := b.NewContext()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ctx.Close() })
			p, err := ctx.NewPage()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Goto(u); err != nil {
				t.Fatal(err)
			}
			return p
		}

		// The view of this build over a shell of the older one; and, once
		// that shell is ready, a page loaded in its place is not sent hello
		// (only hello stops: every answer still carries the nonce).
		t.Run(name+"/an older shell", func(t *testing.T) {
			p := open(t, view)
			until(t, "the view opens the port of an older shell", func() bool {
				return is(frame(p, "/shell.html"), `window.got.includes("open")`)
			})
			// Added after the view's own load listener, so what it sends
			// arrives after anything the view sends at that load.
			if _, err := p.Evaluate(`(uc) => {
				const f = document.querySelector("iframe");
				f.addEventListener("load", () => f.contentWindow.postMessage({ t: "barrier" }, uc));
				f.src = uc + "/record";
			}`, uc); err != nil {
				t.Fatal(err)
			}
			until(t, "the next page hears the barrier", func() bool {
				return is(frame(p, "/record"), `window.got.includes("barrier")`)
			})
			got, err := frame(p, "/record").Evaluate(`window.got.join()`)
			if err != nil {
				t.Fatal(err)
			}
			if got != "barrier" {
				t.Fatalf("a page loaded after ready was sent %v", got)
			}
		})

		// Framed by another site, the view greets no shell.
		t.Run(name+"/framed", func(t *testing.T) {
			p := open(t, stranger+"/frame")
			var v playwright.Frame
			until(t, "the framed view says it refuses, or embeds a shell", func() bool {
				v = frame(p, "/view.html")
				return is(v, `!!window.__wctrView && (window.__wctrView.error !== "" || !!document.querySelector("iframe"))`)
			})
			if !is(v, `window.__wctrView.error !== "" && !document.querySelector("iframe")`) {
				t.Fatal("a framed view embedded a shell")
			}
		})
	}
}
