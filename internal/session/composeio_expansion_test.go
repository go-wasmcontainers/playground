package session

// Regression tests of the review of PR #86 (rounds 3 and 4): the compose
// loader's own budget (compose v0.7.0, one tree.Meter per Load) refuses what
// the playground's pre-check cannot see, before it allocates.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/go-wasmcontainers/playground/internal/composefs"
)

// refuseBudget is what a refused import may allocate: the loader refuses
// before it allocates the expansion, so a refusal stays far from the bound.
const refuseBudget = 64 << 20

func mustRefuse(t *testing.T, label string, files []composefs.File) {
	t.Helper()
	var r rec
	var msg string
	n, d := measured(func() { msg = noEngine().ImportCompose(context.Background(), files, r.report()) })
	t.Logf("%s: refusal %.160q, allocated %d MiB in %v", label, msg, n>>20, d)
	if msg == "" {
		t.Errorf("%s: imported without a refusal", label)
	}
	for _, name := range r.imported {
		if name != "" { // a refusal reports an empty project
			t.Errorf("%s: refused, yet the dashboard was told it imported %q", label, name)
		}
	}
	if n > refuseBudget {
		t.Errorf("%s: allocated %d MiB (budget %d MiB)", label, n>>20, refuseBudget>>20)
	}
}

// extends copies a service after the playground's check: 14 MiB of labels
// are inside the 16 MiB bound, and every extending service holds them again.
func TestRound4ExtendsAmplification(t *testing.T) {
	var b strings.Builder
	b.WriteString("name: demo\nservices:\n  base:\n    image: hello\n    labels:\n      l0: &x \"" + strings.Repeat("A", 1<<20) + "\"\n")
	for i := 1; i < 14; i++ {
		fmt.Fprintf(&b, "      l%d: *x\n", i)
	}
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, "  s%d:\n    extends: {service: base}\n", i)
	}
	mustRefuse(t, "14 MiB of labels x 40 extends", one("compose.yaml", b.String()))
}

// HCL: the playground's check reads YAML only; a variable used N times.
func TestRound4HCLVariable(t *testing.T) {
	var b strings.Builder
	b.WriteString("variable \"X\" {\n  default = \"" + strings.Repeat("A", 1<<20) + "\"\n}\nname = \"demo\"\nservice \"web\" {\n  image = \"hello\"\n  command = [\n")
	for i := 0; i < 500; i++ {
		b.WriteString("    var.X,\n")
	}
	b.WriteString("  ]\n}\n")
	mustRefuse(t, "1 MiB HCL variable x 500 uses", one("compose.hcl", b.String()))
}

// .env interpolation is not counted by CheckExpansion: a 1 MiB variable used
// 64 times is a 1 MiB import that the loader would expand to 64 MiB.
func TestReviewEnvInterpolationBypassesExpansionBound(t *testing.T) {
	val := strings.Repeat("x", 1000<<10)
	var y strings.Builder
	y.WriteString("name: demo\nservices:\n  web:\n    image: hello\n    environment:\n")
	for i := 0; i < 64; i++ {
		y.WriteString("      V" + strconv.Itoa(i) + ": ${BIG}\n")
	}
	// 64 uses x 1000 KiB is 62.5 MiB: over the 16 MiB budget of one load.
	mustRefuse(t, "1 MiB .env variable x 64 uses", []composefs.File{
		{Name: ".env", Data: []byte("BIG=" + val + "\n")},
		{Name: "compose.yaml", Data: []byte(y.String())},
	})
}
