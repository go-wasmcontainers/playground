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

// selectNode clicks the graph, point by point, until the detail pane shows the
// container called label: the graph exposes its box and not where its nodes
// are, so the click is found the way a person finds it, by looking. Every
// click is a real mouse click; the pane is what says which node it hit.
func (d dash) selectNode(label string) {
	d.t.Helper()
	g, ok := d.state().Boxes["topology.graph"]
	if !ok {
		d.t.Fatalf("%s: no topology graph on screen", d.who)
	}
	dpr := 1.0
	if v, err := d.page.Evaluate(`() => window.devicePixelRatio`); err == nil {
		switch x := v.(type) {
		case float64:
			dpr = x
		case int:
			dpr = float64(x)
		}
	}
	const step = 14.0 // CSS px: smaller than a node
	x0, y0 := float64(g.X)/dpr, float64(g.Y)/dpr
	w, h := float64(g.W)/dpr, float64(g.H)/dpr
	for y := step / 2; y < h; y += step {
		for x := step / 2; x < w; x += step {
			if err := d.page.Mouse().Click(x0+x, y0+y); err != nil {
				d.t.Fatal(err)
			}
			time.Sleep(30 * time.Millisecond)
			if strings.Contains(strings.Join(d.state().TopologyDetail, "\n"), label) {
				return
			}
		}
	}
	d.t.Fatalf("%s: no click on the graph selected %q (nodes %q)", d.who, label, d.state().TopologyNodes)
}

// TestComposeExportSelected clicks Export compose as a person does: a container
// of a compose project is selected by a real click in the Topology graph, the
// Export button is clicked, and the file that downloads is named for the
// selected project and holds that project's compose text. A second project
// gives a second, different file; selecting a container of a project that is
// not the imported one downloads nothing.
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

	// importAndUp imports a one-service project through the real file chooser and
	// starts it, so the Topology graph has a container of that project.
	importAndUp := func(project, service, container string) {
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
		d.run("wctr compose config")
		d.until("the held project is "+project, 60*time.Second, func(p ui.Probe) bool {
			return strings.Contains(p.Terminal, "name: "+project)
		})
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
	// export selects the container by a click, clicks Export compose and returns
	// the saved file's name and content.
	export := func(container string) (string, string) {
		t.Helper()
		d.view("Topology")
		d.selectNode(container)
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

	importAndUp("demo", "web", "demo-web-1")
	name1, text1 := export("demo-web-1")
	t.Logf("first export %q:\n%s", name1, text1)
	if name1 != "demo.compose.yaml" {
		t.Errorf("first export named %q, want demo.compose.yaml", name1)
	}
	if !strings.Contains(text1, "name: demo") || !strings.Contains(text1, "web:") || strings.Contains(text1, "other") || strings.Contains(text1, "api:") {
		t.Errorf("first export does not hold the demo project:\n%s", text1)
	}

	importAndUp("other", "api", "other-api-1")
	name2, text2 := export("other-api-1")
	t.Logf("second export %q:\n%s", name2, text2)
	if name2 != "other.compose.yaml" {
		t.Errorf("second export named %q, want other.compose.yaml", name2)
	}
	if !strings.Contains(text2, "name: other") || !strings.Contains(text2, "api:") || strings.Contains(text2, "demo") || strings.Contains(text2, "web:") {
		t.Errorf("second export does not hold the other project:\n%s", text2)
	}
	if text1 == text2 || name1 == name2 {
		t.Errorf("two selections gave one file: %q / %q", name1, name2)
	}

	// The first project is no longer the imported one: selecting it by a click
	// and pressing Export saves nothing, and says why.
	d.view("Topology")
	d.selectNode("demo-web-1")
	if _, err := page.ExpectDownload(func() error { d.click("topology.export"); return nil }, playwright.PageExpectDownloadOptions{Timeout: playwright.Float(2500)}); err == nil {
		t.Error("Export compose of a project that is not the imported one downloaded a file")
	}
	t.Logf("status after the refused export: %q", d.state().Status)
}
