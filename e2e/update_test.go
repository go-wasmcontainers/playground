//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"

	"github.com/go-wasmcontainers/playground/internal/site"
)

// stampBuild renames the build of the site in dir, as a deploy would.
func stampBuild(t *testing.T, dir, from, to string) {
	t.Helper()
	for _, f := range []string{"sw.js", "index.html"} {
		p := filepath.Join(dir, f)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(raw, []byte(from)) {
			t.Fatalf("%s does not name build %s", f, from)
		}
		was, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, bytes.ReplaceAll(raw, []byte(from), []byte(to)), 0o644); err != nil {
			t.Fatal(err)
		}
		// Last-Modified counts in seconds: two builds stamped within one
		// would answer 304 to the browser's update check.
		mod := was.ModTime().Add(2 * time.Second)
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
}

// TestUpdateDuringInstall takes an update while the build after it is still
// installing (two deploys close together): that one keeps the files it has
// already stored, is offered in its turn, and works offline.
func TestUpdateDuringInstall(t *testing.T) {
	if os.Getenv("E2E_URL") != "" {
		t.Skip("E2E_URL set: TestLive only")
	}
	if b := os.Getenv("E2E_BROWSERS"); b != "" && !strings.Contains(b, "chromium") {
		t.Skip("runs in Chromium")
	}
	const second, third = "e2esecond000", "e2ethird0000"

	dir := filepath.Join(t.TempDir(), "site")
	if err := os.CopyFS(dir, os.DirFS(siteDir)); err != nil {
		t.Fatal(err)
	}
	// The third build's app.js is held back until release: its install has
	// started, and cannot end.
	held := make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	files := site.Handler(dir, "/playground", false)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/app.js") && r.URL.Query().Get("v") == third {
			select {
			case <-held:
			case <-r.Context().Done():
				return
			}
		}
		files.ServeHTTP(w, r)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { release(); srv.Close() })
	url := "http://" + l.Addr().String() + "/playground/?ui=terminal"

	pw, err := playwright.Run()
	if err != nil {
		t.Fatal(err)
	}
	defer pw.Stop()
	browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{Headless: playwright.Bool(true), Timeout: playwright.Float(180000)})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	ctx, err := browser.NewContext()
	if err != nil {
		t.Fatal(err)
	}
	page, err := ctx.NewPage()
	if err != nil {
		t.Fatal(err)
	}
	b := tab{t, page, "chromium"}
	if _, err := page.Goto(url); err != nil {
		t.Fatal(err)
	}
	b.ready()
	first := b.eval(`() => window.__playground.state.build`).(string)
	stored := func(build string) string {
		return fmt.Sprintf(`caches.open("shell-%s").then((c) => c.keys()).then((k) => k.length)`, build)
	}
	want := num(b.eval(`() => ` + stored(first)))
	if want < 2 {
		t.Fatalf("the first build stored %v files", want)
	}
	reload := page.Locator(`button:text-is("Reload to update")`)
	take := func(build string) {
		t.Helper()
		b.until(build+" not offered", `() => !!(window.__playground && window.__playground.state.update)`, 60*time.Second)
		if err := reload.Click(); err != nil {
			t.Fatal(err)
		}
		b.until("not on "+build, fmt.Sprintf(`() => !!(window.__playground && window.__playground.state.build === %q)`, build), 60*time.Second)
		b.ready()
		b.until(build+" not activated", `() => navigator.serviceWorker.getRegistration().then((r) => r.active.state === "activated")`, 30*time.Second)
	}

	stampBuild(t, dir, first, second)
	b.eval(`() => window.__playground.checkUpdate()`)
	b.until("the second build is not waiting", `() => navigator.serviceWorker.getRegistration().then((r) => !!r.waiting && !r.installing)`, 60*time.Second)

	stampBuild(t, dir, second, third)
	b.eval(`() => { navigator.serviceWorker.getRegistration().then((r) => r.update()); }`)
	b.until("the third build has not stored all but app.js",
		fmt.Sprintf(`() => navigator.serviceWorker.getRegistration().then(async (r) => !!r.waiting && !!r.installing && await %s === %v)`, stored(third), want-1), 60*time.Second)

	take(second)
	if v := b.eval(`() => navigator.serviceWorker.getRegistration().then((r) => !!r.installing)`); v != true {
		t.Fatal("the third build's install ended early: the test measured nothing")
	}
	release()
	// Offered without a reload, though it was installing when the page loaded.
	take(third)
	if got := num(b.eval(`() => ` + stored(third))); got != want {
		t.Errorf("the third build runs with %v stored files, want %v", got, want)
	}
	// Its activation cleared the builds before it.
	b.until("older shells kept", fmt.Sprintf(`() => caches.keys().then((k) => k.filter((n) => n.startsWith("shell-")).join() === "shell-%s")`, third), 10*time.Second)
	if err := ctx.SetOffline(true); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Reload(); err != nil {
		t.Fatalf("offline reload: %v", err)
	}
	b.ready()
}
