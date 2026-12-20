//go:build e2e

package e2e

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mxschmitt/playwright-go"

	"github.com/go-wasmcontainers/dashboard/ui"
)

type point struct{ x, y float64 }

// detail is the Topology detail pane's text. Only that is read after a click
// (not the whole probe, whose terminal text makes it slow to move).
func (d dash) detail() string {
	v, err := d.page.Evaluate(`() => { const s = window.__dashboard && window.__dashboard.state(); return s ? (JSON.parse(s).TopologyDetail || []).join("\n") : "" }`)
	if err != nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// clickAt is a real mouse click at a point of the graph (CSS px, from its
// top-left corner) and the detail pane's text once the dashboard has drawn.
func (d dash) clickAt(g ui.Box, p point) string {
	d.t.Helper()
	dpr := 1.0
	if v, err := d.page.Evaluate(`() => window.devicePixelRatio`); err == nil {
		switch x := v.(type) {
		case float64:
			dpr = x
		case int:
			dpr = float64(x)
		}
	}
	if err := d.page.Mouse().Click(float64(g.X)/dpr+p.x, float64(g.Y)/dpr+p.y); err != nil {
		d.t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	return d.detail()
}

// findNodes clicks the graph until the detail pane has shown every container
// of labels, and returns where each one was hit. The dashboard exposes the
// graph's box, not where its nodes are (the page is one canvas: no element,
// no accessible tree to ask), so the nodes are found the way a person finds
// them, by looking: a coarse grid first, a finer one only if that missed.
func (d dash) findNodes(labels ...string) map[string]point {
	d.t.Helper()
	g, ok := d.state().Boxes["topology.graph"]
	if !ok {
		d.t.Fatalf("%s: no topology graph on screen", d.who)
	}
	dpr := 1.0
	if v, err := d.page.Evaluate(`() => window.devicePixelRatio`); err == nil {
		if x, ok := v.(float64); ok {
			dpr = x
		}
	}
	w, h := float64(g.W)/dpr, float64(g.H)/dpr
	found := map[string]point{}
	for _, step := range []float64{28, 14} {
		for y := step / 2; y < h; y += step {
			for x := step / 2; x < w; x += step {
				det := d.clickAt(g, point{x, y})
				for _, l := range labels {
					if _, done := found[l]; !done && strings.Contains(det, l) {
						found[l] = point{x, y}
					}
				}
				if len(found) == len(labels) {
					return found
				}
			}
		}
	}
	d.t.Fatalf("%s: found %v of %q on the graph (nodes %q)", d.who, found, labels, d.state().TopologyNodes)
	return nil
}

// selectAt clicks where findNodes saw the container and requires the pane to
// show it, so a layout that moved is an error and not a click on nothing. It
// proves the click only when the pane did not already name the container. The
// scan leaves the last container it found selected, so when that is the one
// asked for (the first call after findNodes may be), the pane already names it
// and a click that missed the node may leave it so: then it is the download
// check, not selectAt, that would reveal a moved layout. (A click on the
// background clears the selection, and selectAt then fails itself.)
func (d dash) selectAt(p point, label string) {
	d.t.Helper()
	g := d.state().Boxes["topology.graph"]
	det := d.clickAt(g, p)
	for end := time.Now().Add(3 * time.Second); !strings.Contains(det, label) && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
		det = d.detail()
	}
	if !strings.Contains(det, label) {
		d.t.Fatalf("%s: the click at %v did not select %q within 3 s (pane: %q)", d.who, p, label, det)
	}
}

// TestComposeExportSelected clicks Export compose as a person does: a container
// of a compose project is selected by a real click in the Topology graph, the
// Export button is clicked, and the file that downloads is named for the
// selected project and holds that project's compose text. A second project
// gives a second, different file; a container of a project that is not the
// imported one saves no file.
func TestComposeExportSelected(t *testing.T) {
	pw, err := playwright.Run()
	if err != nil {
		t.Fatal(err)
	}
	defer pw.Stop()
	browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{Headless: playwright.Bool(true), Timeout: playwright.Float(180000)})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	defer browser.Close()
	ctx, err := browser.NewContext(playwright.BrowserNewContextOptions{AcceptDownloads: playwright.Bool(true), Viewport: &playwright.Size{Width: 1280, Height: 800}})
	if err != nil {
		t.Fatal(err)
	}
	page, err := ctx.NewPage()
	if err != nil {
		t.Fatal(err)
	}
	var log []string
	page.On("pageerror", func(err error) { log = append(log, "pageerror: "+err.Error()) })
	page.On("dialog", func(dlg playwright.Dialog) { _ = dlg.Accept() }) // "replace the files held?"
	d := dash{t, page, "chromium/compose-export", &log}
	if _, err := page.Goto(serve(t, false)); err != nil {
		t.Fatal(err)
	}
	d.ready()

	// importProject imports a one-service project through the real file chooser
	// and waits until the session holds it.
	importProject := func(project, service string) {
		t.Helper()
		d.view("Topology")
		d.until("the compose buttons", 10*time.Second, func(p ui.Probe) bool { _, ok := p.Boxes["topology.import"]; return ok })
		text := "name: " + project + "\nservices:\n  " + service + ":\n    image: lab\n    command: [\"count\",\"100000\",\"100\"]\n"
		fc, err := page.ExpectFileChooser(func() error { d.click("topology.import"); return nil })
		if err != nil {
			t.Fatalf("Import compose opened no file chooser: %v", err)
		}
		if err := fc.SetFiles([]playwright.InputFile{{Name: "compose.yaml", MimeType: "text/yaml", Buffer: []byte(text)}}); err != nil {
			t.Fatal(err)
		}
		// The detail pane may be showing a selected container, not the preview:
		// the terminal says which project the session now holds.
		before := strings.Count(d.state().Terminal, "name: "+project)
		d.run("wctr compose config")
		d.until("the held project is "+project, 60*time.Second, func(p ui.Probe) bool {
			return strings.Count(p.Terminal, "name: "+project) > before
		})
	}
	// up starts the held project and waits for its container in the graph.
	up := func(container string) {
		t.Helper()
		d.run("wctr compose up -d")
		d.until(container+" started", 120*time.Second, func(p ui.Probe) bool {
			return strings.Contains(p.Terminal, "Container "+container+"  Started")
		})
		d.view("Topology")
		d.until(container+" in the graph", 30*time.Second, func(p ui.Probe) bool {
			for _, n := range p.TopologyNodes {
				if strings.Contains(n, container) {
					return true
				}
			}
			return false
		})
	}
	// nodes is where findNodes saw each container; export selects one by a click
	// at its point, clicks Export compose and returns the saved file's name and
	// content.
	var nodes map[string]point
	export := func(container string) (string, string) {
		t.Helper()
		d.view("Topology")
		d.selectAt(nodes[container], container)
		dl, err := page.ExpectDownload(func() error { d.click("topology.export"); return nil }, playwright.PageExpectDownloadOptions{Timeout: playwright.Float(15000)})
		if err != nil {
			t.Fatalf("Export compose with %s selected downloaded nothing: %v\nconsole: %s", container, err, strings.Join(log, "\n"))
		}
		path, err := dl.Path()
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return dl.SuggestedFilename(), string(b)
	}

	// Both projects run, so the graph is complete and stays as it is: the nodes
	// are found once, and every later selection is a click at a known point.
	importProject("demo", "web")
	up("demo-web-1")
	importProject("other", "api")
	up("other-api-1")
	d.view("Topology")
	nodes = d.findNodes("demo-web-1", "other-api-1")

	// "other" is the imported project: its container exports it.
	name2, text2 := export("other-api-1")
	t.Logf("first export %q:\n%s", name2, text2)
	if name2 != "other.compose.yaml" {
		t.Errorf("first export named %q, want other.compose.yaml", name2)
	}
	if !strings.Contains(text2, "name: other") || !strings.Contains(text2, "api:") || strings.Contains(text2, "demo") || strings.Contains(text2, "web:") {
		t.Errorf("first export does not hold the other project:\n%s", text2)
	}

	// Import "demo" again (the files held are replaced): another selection,
	// another file.
	importProject("demo", "web")
	name1, text1 := export("demo-web-1")
	t.Logf("second export %q:\n%s", name1, text1)
	if name1 != "demo.compose.yaml" {
		t.Errorf("second export named %q, want demo.compose.yaml", name1)
	}
	if !strings.Contains(text1, "name: demo") || !strings.Contains(text1, "web:") || strings.Contains(text1, "other") || strings.Contains(text1, "api:") {
		t.Errorf("second export does not hold the demo project:\n%s", text1)
	}
	if text1 == text2 || name1 == name2 {
		t.Errorf("two selections gave one file: %q / %q", name1, name2)
	}

	// "other" is no longer the imported project. Its container can still be
	// selected, and clicking Export saves no file within 2.5 s. That is all this
	// proves: whether the button is disabled or the click is refused (a refusal
	// goes to Topology.Status, which the probe does not expose) is not told apart.
	d.view("Topology")
	d.selectAt(nodes["other-api-1"], "other-api-1")
	if _, err := page.ExpectDownload(func() error { d.click("topology.export"); return nil }, playwright.PageExpectDownloadOptions{Timeout: playwright.Float(2500)}); err == nil {
		t.Error("Export compose of a project that is not the imported one downloaded a file")
	}
}
