package main

import (
	"testing"
	"time"
)

// A quiet heap can stay fragmented after a collection. Bound both the work
// spent retrying and the delay before noticing newly unreachable objects.
func TestIdleReleaseFragmentation(t *testing.T) {
	h := heapSample{live: 1 << 30, inUse: 2 << 30}
	var r idleReleaser
	var calls, last int
	for tick := 1; tick <= 60; tick++ {
		r.check(h, func() heapSample {
			calls++
			last = tick
			return h
		})
		if last == 0 || time.Duration(tick-last)*idleCheck >= 2*time.Minute {
			t.Fatalf("no collection for %d checks", tick-last)
		}
	}
	if calls > 10 {
		t.Fatalf("%d full collections in ten idle minutes", calls)
	}
}

func TestIdleReleaseAfterBackoff(t *testing.T) {
	for _, reason := range []string{"burst", "gradual", "free pages"} {
		t.Run(reason, func(t *testing.T) {
			h := heapSample{live: 1 << 30, inUse: 2 << 30}
			var r idleReleaser
			calls := 0
			release := func() heapSample { calls++; return h }
			for range 7 {
				r.check(h, release)
			}
			before := calls
			switch reason {
			case "burst":
				h.allocs += 2 * idleAlloc
				r.check(h, release)
			case "gradual":
				h.allocs += idleAlloc / 2
				r.check(h, release)
				h.allocs += idleAlloc / 2
			case "free pages":
				h.free += 2 * idleExcess
			}
			if calls != before {
				t.Fatal("forced a collection during the burst or before enough accumulated")
			}
			r.check(h, func() heapSample {
				calls++
				h.inUse -= 2 * idleExcess
				return h
			})
			if calls != before+1 {
				t.Fatal("missed the first idle check with new work")
			}
			r.check(h, release)
			if calls != before+2 {
				t.Fatal("still backing off after returning memory")
			}
		})
	}
}
