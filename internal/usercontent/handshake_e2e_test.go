//go:build e2e

package usercontent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"
)

// probePage embeds the shell and says nothing by itself: the test does the
// talking, as the framing window (say) or as a sibling frame of the same
// origin (sibling), and reads what the shell said (got) and whether it opened
// a port (inner, the number of frames in the shell, readable across origins).
const probePage = `<!doctype html><script>
window.got = [];
const UC = %q;
const shell = () => document.getElementById("s").contentWindow;
window.addEventListener("message", (e) => { if (e.origin === UC) window.got.push(e.data); });
window.say = (m) => shell().postMessage(m, UC);
window.sibling = (m) => {
  const f = document.createElement("iframe");
  f.srcdoc = "<script>parent.document.getElementById('s').contentWindow.postMessage(" + JSON.stringify(m) + ", " + JSON.stringify(UC) + ")</scr" + "ipt>";
  document.body.appendChild(f);
};
window.inner = () => shell().length;
window.addEventListener("load", () => {
  const f = document.createElement("iframe");
  f.id = "s";
  f.onload = () => { window.loaded = true; };
  f.src = UC + "/shell.html" + location.search + "#" + %q;
  document.body.appendChild(f);
});
</script><body></body>`

// TestShellHandshake: the shell is silent until the framing window of the
// playground's origin says hello with the nonce, and then answers that origin
// only. E2E_BROWSERS names the browsers (default chromium). Playwright's
// Firefox runs no service workers, so it runs the cases without a session.
//
//	go test -tags e2e -run TestShellHandshake ./internal/usercontent/
func TestShellHandshake(t *testing.T) {
	ucMux := http.NewServeMux()
	uc := "http://localhost:" + listen(t, ucMux)
	probe := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, probePage, uc, nonce)
	}
	views, strangers := http.NewServeMux(), http.NewServeMux()
	views.HandleFunc("/probe", probe)
	strangers.HandleFunc("/probe", probe)
	play := "http://127.0.0.1:" + listen(t, views)
	stranger := "http://127.0.0.1:" + listen(t, strangers)

	dir := t.TempDir()
	if err := Render(play, dir, true); err != nil {
		t.Fatal(err)
	}
	files := http.FileServer(http.Dir(dir))
	ucMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/s/") {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})

	pw, err := playwright.Run(&playwright.RunOptions{SkipInstallBrowsers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pw.Stop()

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

		// A session needs the service worker.
		queries := map[string]string{"no session": ""}
		if name == "chromium" {
			queries["session"] = "?s=" + sid
		}
		for mode, query := range queries {
			t.Run(name+"/"+mode, func(t *testing.T) {
				handshake(t, b, play, stranger, query)
			})
		}
	}
}

func handshake(t *testing.T, b playwright.Browser, play, stranger, query string) {
	const wrong = "WRONGnonceWRONGnonce123"
	session := query != ""
	msg := func(kind, n string) map[string]any {
		return map[string]any{"t": kind, "nonce": n, "id": "p1", "port": 8080, "path": "/"}
	}
	open := func(t *testing.T, origin string) playwright.Page {
		ctx, err := b.NewContext()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ctx.Close() })
		p, err := ctx.NewPage()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Goto(origin + "/probe" + query); err != nil {
			t.Fatal(err)
		}
		if _, err := p.WaitForFunction("window.loaded === true", nil); err != nil {
			t.Fatal(err)
		}
		return p
	}
	eval := func(t *testing.T, p playwright.Page, expr string, arg ...any) string {
		v, err := p.Evaluate(expr, arg...)
		if err != nil {
			t.Fatal(err)
		}
		j, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(j)
	}
	say := func(t *testing.T, p playwright.Page, who, kind, n string) {
		eval(t, p, "(m) => { "+who+"(m); }", msg(kind, n))
	}
	// heard waits for the shell to have said t.
	heard := func(t *testing.T, p playwright.Page, kind string) {
		if _, err := p.WaitForFunction("(k) => window.got.some((m) => m.t === k)", kind, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(15000)}); err != nil {
			t.Fatalf("no %s: %s", kind, eval(t, p, "window.got"))
		}
	}
	// barrier returns once the shell has answered a ping: it takes messages
	// in order, so whatever was posted to it before has been handled. Each
	// ping has its own id: an earlier one's answer does not do.
	barriers := 0
	barrier := func(t *testing.T, p playwright.Page) {
		barriers++
		m := msg("ping", nonce)
		id := fmt.Sprintf("barrier%d", barriers)
		m["id"] = id
		eval(t, p, "(m) => { say(m); }", m)
		if _, err := p.WaitForFunction("(id) => window.got.some((m) => m.t === 'ping' && m.id === id)", id, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(15000)}); err != nil {
			t.Fatalf("no answer to %s: %s", id, eval(t, p, "window.got"))
		}
	}
	// silent: what was posted so far got no answer and opened no port: the
	// shell has said its ready and the barrier's ping, and nothing else.
	// greeted says the hello has been said already.
	silent := func(t *testing.T, p playwright.Page, greeted bool) {
		if !greeted {
			say(t, p, "say", "hello", nonce)
			heard(t, p, "ready")
		}
		barrier(t, p)
		if n := eval(t, p, "window.got.map((m) => m.t)"); n != `["ready","ping"]` {
			t.Fatalf("the shell said %s", eval(t, p, "window.got"))
		}
		if n := eval(t, p, "window.inner()"); n != "0" {
			t.Fatalf("the shell opened a port (%s frames)", n)
		}
	}

	t.Run("before hello", func(t *testing.T) {
		p := open(t, play)
		say(t, p, "say", "ping", nonce)
		say(t, p, "say", "open", nonce)
		silent(t, p, false)
		say(t, p, "say", "open", nonce)
		if session {
			if _, err := p.WaitForFunction("window.inner() === 1", nil, playwright.PageWaitForFunctionOptions{Timeout: playwright.Float(15000)}); err != nil {
				t.Fatalf("open opened no port: %v", err)
			}
			return
		}
		barrier(t, p)
		if n := eval(t, p, "window.inner()"); n != "0" {
			t.Fatalf("a shell with no session opened a port (%s frames)", n)
		}
	})

	t.Run("wrong nonce", func(t *testing.T) {
		p := open(t, play)
		for _, k := range []string{"hello", "ping", "open"} {
			say(t, p, "say", k, wrong)
		}
		silent(t, p, false)
	})

	t.Run("wrong nonce after hello", func(t *testing.T) {
		p := open(t, play)
		say(t, p, "say", "hello", nonce)
		heard(t, p, "ready")
		say(t, p, "say", "ping", wrong)
		say(t, p, "say", "open", wrong)
		silent(t, p, true)
	})

	t.Run("another window of the origin", func(t *testing.T) {
		p := open(t, play)
		for _, k := range []string{"hello", "ping", "open"} {
			say(t, p, "sibling", k, nonce)
		}
		silent(t, p, false)
	})

	t.Run("another window of the origin after hello", func(t *testing.T) {
		p := open(t, play)
		say(t, p, "say", "hello", nonce)
		heard(t, p, "ready")
		say(t, p, "sibling", "ping", nonce)
		say(t, p, "sibling", "open", nonce)
		silent(t, p, true)
	})

	// The stranger hears nothing whatever the shell does (the shell speaks to
	// the playground's origin only); what it must not do is obey. Nothing
	// tells it when the shell is done, so these two waits are fixed.
	t.Run("another origin", func(t *testing.T) {
		p := open(t, stranger)
		say(t, p, "say", "hello", nonce)
		time.Sleep(2 * time.Second) // the service worker, were hello obeyed
		say(t, p, "say", "open", nonce)
		time.Sleep(2 * time.Second)
		if n := eval(t, p, "[window.got.length, window.inner()]"); n != "[0,0]" {
			t.Fatalf("a stranger was heard: answers and frames %s", n)
		}
	})

	shellFrame := func(t *testing.T, p playwright.Page) playwright.Frame {
		for _, f := range p.Frames() {
			if strings.Contains(f.URL(), "/shell.html") {
				return f
			}
		}
		t.Fatal("no shell frame")
		return nil
	}

	if !session {
		t.Run("a playground that never says hello", func(t *testing.T) {
			p := open(t, play)
			shell := shellFrame(t, p)
			// Polled: the shell's CSP refuses the eval of WaitForFunction.
			deadline := time.Now().Add(20 * time.Second)
			for {
				txt, err := shell.TextContent("body")
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(txt, "out of date") {
					// The button the hint names is the one the page shows.
					app, err := os.ReadFile("../../web/app.js")
					if err != nil {
						t.Fatal(err)
					}
					const label = `"Reload to update"`
					if !strings.Contains(txt, label) || !strings.Contains(string(app), label) {
						t.Fatalf("the hint and web/app.js do not both say %s: %q", label, txt)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the shell never said why it stays empty: %q", txt)
				}
				time.Sleep(200 * time.Millisecond)
			}
			say(t, p, "say", "hello", nonce)
			heard(t, p, "ready")
			if txt, err := shell.TextContent("body"); err != nil || strings.TrimSpace(txt) != "" {
				t.Fatalf("after hello: %q %v", txt, err)
			}
		})
		return
	}

	// forge dispatches, in the shell, a request as the service worker would
	// send it, except for where it says it comes from. With answer, it waits
	// for what the shell says on the request's port.
	const forge = `async ([sid, origin, fromWorker, answer]) => {
		const worker = (await navigator.serviceWorker.ready).active;
		const c = new MessageChannel();
		const said = new Promise((done) => {
			c.port1.onmessage = (e) => done(e.data);
			setTimeout(() => done(null), 10000);
		});
		const data = {t: "req", sid, id: "FORGEDforgedFORGEDforged", port: 8080, method: "GET", path: "/forged", headers: []};
		navigator.serviceWorker.dispatchEvent(new MessageEvent("message", {data, ports: [c.port2], origin: origin || location.origin, source: fromWorker ? worker : null}));
		return answer ? await said : null;
	}`
	// A request that does not come from this origin's service worker is not
	// relayed: each case is wrong in one thing only.
	for _, c := range []struct {
		name, origin string
		fromWorker   bool
	}{
		{"a worker message without a worker", "", false},
		{"a worker message of another origin", "https://evil.example", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := open(t, play)
			say(t, p, "say", "hello", nonce)
			heard(t, p, "ready")
			if _, err := shellFrame(t, p).Evaluate(forge, []any{sid, c.origin, c.fromWorker, false}); err != nil {
				t.Fatal(err)
			}
			silent(t, p, true)
		})
	}

	t.Run("a request before hello", func(t *testing.T) {
		p := open(t, play)
		got, err := shellFrame(t, p).Evaluate(forge, []any{sid, "", true, true})
		if err != nil {
			t.Fatal(err)
		}
		if j, _ := json.Marshal(got); string(j) != `{"status":503,"t":"error"}` {
			t.Fatalf("before hello the worker was told %s", j)
		}
		silent(t, p, false)
	})
}
