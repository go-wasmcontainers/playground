package session

import (
	"fmt"
	"reflect"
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

// Reports that leave by Goexit and by panic can come in any order in one
// delivery. Whatever the order, each report is made once and in order, the
// first panic is raised again in the delivering goroutine, and a later
// delivery is made directly, not only queued.
func TestMixedGoexitPanicDeliveries(t *testing.T) {
	const (
		normal = iota
		goexit
		panics
	)
	cases := []struct {
		name  string
		kinds []int
		want  any // the first panic, nil when none
	}{
		{"goexit,panic,normal", []int{goexit, panics, normal}, "boom 1"},
		{"panic,goexit,normal", []int{panics, goexit, normal}, "boom 0"},
		{"goexit,goexit,normal", []int{goexit, goexit, normal}, nil},
		// Two panics, with or without a Goexit between them: the FIRST is raised
		// again, not the last.
		{"panic,goexit,panic", []int{panics, goexit, panics}, "boom 0"},
		{"panic,panic", []int{panics, panics}, "boom 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &importedProject{}
			var mu sync.Mutex
			var told []string
			note := func(x string) { mu.Lock(); told = append(told, x); mu.Unlock() }
			var calls reportCalls
			var want []string
			for i, k := range tc.kinds {
				i, k := i, k
				name := fmt.Sprintf("r%d", i)
				want = append(want, name)
				calls.add(func() {
					note(name)
					switch k {
					case goexit:
						runtime.Goexit()
					case panics:
						panic(fmt.Sprintf("boom %d", i))
					}
				})
			}
			type outcome struct{ recovered any }
			done := make(chan outcome, 1)
			go func() {
				var o outcome
				defer func() { o.recovered = recover(); done <- o }()
				p.deliver(calls)
			}()
			select {
			case o := <-done:
				if o.recovered != tc.want {
					t.Errorf("raised %v, want %v", o.recovered, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("deliver did not end")
			}
			mu.Lock()
			got := append([]string(nil), told...)
			mu.Unlock()
			if !reflect.DeepEqual(got, want) {
				t.Errorf("told %q, want %q", got, want)
			}
			var again reportCalls
			again.add(func() { note("later") })
			p.deliver(again)
			mu.Lock()
			defer mu.Unlock()
			if len(told) != len(want)+1 || told[len(told)-1] != "later" {
				t.Errorf("a later delivery was only queued: %q", told)
			}
		})
	}
}
