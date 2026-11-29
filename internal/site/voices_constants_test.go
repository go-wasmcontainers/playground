package site

import (
	"os"
	"regexp"
	"strconv"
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
