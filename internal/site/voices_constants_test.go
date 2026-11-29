package site

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/wasmdesk/wasmbox/audioring"
)

// TestVoicesConstants ties the page's two voices literals (web/audio.js) to
// audioring's own: the page cannot import Go, so the numbers are copied and this
// test is what keeps the copy honest across an audioring bump.
func TestVoicesConstants(t *testing.T) {
	src, err := os.ReadFile("../../web/audio.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		want int
	}{
		{"CTL_BYTES", audioring.VoicesSABBytes()},
		{"MIX_RATE", audioring.MixRate},
		{"BANK_BYTES", audioring.MaxBankBytes},
	} {
		m := regexp.MustCompile(`const ` + c.name + ` = ([^;]+);`).FindSubmatch(src)
		if m == nil {
			t.Errorf("web/audio.js has no %s", c.name)
			continue
		}
		var got int
		if n, err := strconv.Atoi(string(m[1])); err == nil {
			got = n
		} else if string(m[1]) == "16 << 20" {
			got = 16 << 20
		} else {
			t.Errorf("%s = %q: not a literal this test reads", c.name, m[1])
			continue
		}
		if got != c.want {
			t.Errorf("web/audio.js %s = %d, audioring says %d", c.name, got, c.want)
		}
	}
}

// TestValidateVoicesUsesTheConstants ties the USE of the constants, not only
// their declaration: a check turned back into `<`, or into a bare literal, leaves
// TestVoicesConstants green and lets a larger (or smaller-than-mapped) buffer or
// another rate through. validateVoices must compare each with the strict !== and
// refuse a growable buffer.
func TestValidateVoicesUsesTheConstants(t *testing.T) {
	src, err := os.ReadFile("../../web/audio.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)function validateVoices\(m\) \{(.*?)\n  \}\n`).FindSubmatch(src)
	if m == nil {
		t.Fatal("web/audio.js has no validateVoices to read")
	}
	body := string(m[1])
	for _, want := range []string{
		`m.ctl.byteLength !== CTL_BYTES`,
		`m.bank.byteLength !== BANK_BYTES`,
		`m.mixRate !== MIX_RATE`,
		`m.ctl.growable || m.bank.growable`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("validateVoices does not contain %q", want)
		}
	}
	// Each comparison must refuse (return null) on the same line.
	for _, want := range []string{`CTL_BYTES`, `BANK_BYTES`, `MIX_RATE`, `growable`} {
		re := regexp.MustCompile(`(?m)^.*` + want + `.*return null;`)
		if !re.MatchString(body) {
			t.Errorf("no line of validateVoices refuses on %s", want)
		}
	}
}
