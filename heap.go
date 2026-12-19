package main

import (
	"runtime/debug"
	"runtime/metrics"
	"time"

	"github.com/stencil-hq/ovnfs/api"
)

// Check for a quiet interval after a burst, backing off for at most two
// minutes when a forced collection finds little memory it can return.
const (
	idleCheck  = 10 * time.Second
	idleAlloc  = 16 << 20
	idleExcess = 16 << 20
)

// heapMetrics are the runtime/metrics samples readHeap takes, in heapSample order.
var heapMetrics = [...]string{
	"/gc/heap/live:bytes",
	"/memory/classes/heap/objects:bytes",
	"/memory/classes/heap/unused:bytes",
	"/memory/classes/heap/free:bytes",
	"/memory/classes/total:bytes",
	"/memory/classes/heap/released:bytes",
	"/gc/heap/allocs:bytes",
}

// heapSample is the Go runtime's memory as memory policy and status see it.
type heapSample struct {
	live   uint64 // heap the last collection found reachable
	inUse  uint64 // heap spans holding objects: live, garbage and fragmentation
	free   uint64 // free heap still backed by memory, not yet returned to the OS
	held   uint64 // all memory the runtime holds from the OS, heap or not, minus what it returned
	allocs uint64 // cumulative heap allocation
}

// readHeap samples the runtime's memory statistics without stopping the world.
func readHeap() heapSample {
	var s [len(heapMetrics)]metrics.Sample
	for i, name := range heapMetrics {
		s[i].Name = name
	}
	metrics.Read(s[:])
	v := func(i int) uint64 { return s[i].Value.Uint64() }
	return heapSample{live: v(0), inUse: v(1) + v(2), free: v(3), held: v(4) - v(5), allocs: v(6)}
}

// reportHeap fills the status fields that make the daemon's memory visible
// without a profile.
func reportHeap(s *api.Status) {
	h := readHeap()
	s.HeapLive, s.HeapInUse, s.GoHeld = int64(h.live), int64(h.inUse), int64(h.held)
	s.Footprint = footprint()
}

// Heap spans with a few live objects can stay well above the live heap
// indefinitely. Don't force another full GC every tick for the same spans.
type idleReleaser struct {
	last    uint64     // allocations at the last check
	after   heapSample // immediately after the last release
	backoff int        // quiet checks to skip after a low-yield release
	left    int
}

func (r *idleReleaser) check(h heapSample, release func() heapSample) {
	quiet := h.allocs-r.last < idleAlloc
	r.last = h.allocs
	if !quiet || h.inUse+h.free <= h.live+idleExcess {
		r.backoff, r.left = 0, 0
		return
	}
	// A burst spread over several ticks or pages freed by a regular GC
	// can make a collection worthwhile before the next retry.
	if r.left > 0 && h.allocs-r.after.allocs < idleAlloc && h.free < r.after.free+idleExcess {
		r.left--
		return
	}
	r.after = release()
	r.last = r.after.allocs
	if h.inUse+h.free >= r.after.inUse+r.after.free+idleExcess {
		r.backoff = 0
	} else {
		r.backoff = min(2*r.backoff+1, int(2*time.Minute/idleCheck)-1)
	}
	r.left = r.backoff
}

// releaseIdle returns garbage and free heap to the OS after a burst.
func releaseIdle() {
	r := idleReleaser{last: readHeap().allocs}
	for range time.Tick(idleCheck) {
		r.check(readHeap(), func() heapSample {
			debug.FreeOSMemory()
			return readHeap()
		})
	}
}
