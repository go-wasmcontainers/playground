package session

import (
	"runtime"
	"sync"
	"testing"
	"time"
)

// A report that calls runtime.Goexit (t.FailNow from a report, say) is not a
// panic, so recover does not see it: delivery must still end cleanly. The
// reports queued behind it are made, and a later operation delivers normally
// instead of only queueing behind a delivery that never ends.
func TestGoexitReportStrandsNothing(t *testing.T) {
	p := &importedProject{}
	var mu sync.Mutex
	var told []string
	note := func(x string) { mu.Lock(); told = append(told, x); mu.Unlock() }
	var calls reportCalls
	calls.add(func() { note("first"); runtime.Goexit() })
	calls.add(func() { note("second") })
	finished := make(chan bool, 1)
	go func() {
		completed := false
		defer func() { finished <- completed }()
		p.deliver(calls)
		completed = true
	}()
	select {
	case completed := <-finished:
		if completed {
			t.Error("deliver returned normally; the Goexit was swallowed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deliver did not end")
	}
	mu.Lock()
	got := append([]string(nil), told...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Errorf("after the Goexit, told %q, want [first second]", got)
	}
	var again reportCalls
	again.add(func() { note("later") })
	p.deliver(again)
	mu.Lock()
	defer mu.Unlock()
	if len(told) != 3 || told[2] != "later" {
		t.Errorf("a later delivery was only queued: %q", told)
	}
}
