package usercontent_test

import (
	"os"
	"strings"
	"testing"
)

// The second-origin CI job installs the Playwright driver and browsers of the
// root go.mod, and runs them with the secondorigin built by tools/secondorigin:
// both modules must require the same playwright-go.
func TestSecondOriginPlaywrightVersion(t *testing.T) {
	version := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require "))
			if len(f) >= 2 && f[0] == "github.com/mxschmitt/playwright-go" {
				return f[1]
			}
		}
		t.Fatalf("%s does not require playwright-go", path)
		return ""
	}
	root, tool := version("../../go.mod"), version("../../tools/secondorigin/go.mod")
	if root != tool {
		t.Fatalf("playwright-go is %s in go.mod and %s in tools/secondorigin/go.mod", root, tool)
	}
}
