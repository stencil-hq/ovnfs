package nfs

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/stencil-hq/ovnfs/internal/kept"
)

// slottedTestFS wraps testFS so each top-level directory ("co1", "co2", ...)
// receives its own checkout slot encoded as slot<<sizeBucketBits | localID,
// mirroring export.Router, and lets tests pause WriteAt per checkout slot.
type slottedTestFS struct {
	*testFS
	slotMu  sync.Mutex
	slots   map[string]uint16
	seq     map[uint16]uint64
	gateMu  sync.Mutex
	gates   map[uint16]*slotGate
	failErr map[uint16]*atomic.Int32
}

type slotGate struct {
	entered chan string
	allow   chan struct{}
	once    sync.Once
}

func (g *slotGate) release() { g.once.Do(func() { close(g.allow) }) }

func newSlottedTestFS(t testing.TB) *slottedTestFS {
	return &slottedTestFS{
		testFS:  newTestFS(t),
		slots:   make(map[string]uint16),
		seq:     make(map[uint16]uint64),
		gates:   make(map[uint16]*slotGate),
		failErr: make(map[uint16]*atomic.Int32),
	}
}

func (f *slottedTestFS) registerSlot(t testing.TB, name string, slot uint16) {
	t.Helper()
	if err := os.MkdirAll(f.host(name), 0o755); err != nil {
		t.Fatal(err)
	}
	f.slotMu.Lock()
	f.slots[name] = slot
	f.slotMu.Unlock()
}

func (f *slottedTestFS) blockSlot(t testing.TB, slot uint16) *slotGate {
	t.Helper()
	g := &slotGate{entered: make(chan string, 16), allow: make(chan struct{})}
	f.gateMu.Lock()
	f.gates[slot] = g
	f.gateMu.Unlock()
	t.Cleanup(g.release)
	return g
}

func (f *slottedTestFS) failSlot(slot uint16, errno syscall.Errno) {
	f.gateMu.Lock()
	a := f.failErr[slot]
	if a == nil {
		a = &atomic.Int32{}
		f.failErr[slot] = a
	}
	f.gateMu.Unlock()
	a.Store(int32(errno))
}

func (f *slottedTestFS) slotForPath(p string) uint16 {
	p = clean(p)
	if p == "" {
		return 0
	}
	top, _, _ := strings.Cut(p, "/")
	f.slotMu.Lock()
	slot := f.slots[top]
	f.slotMu.Unlock()
	return slot
}

func (f *slottedTestFS) FileID(p string) uint64 {
	p = clean(p)
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.ids[p]; ok {
		return id
	}
	slot := f.slotForPath(p)
	var id uint64
	if slot == 0 {
		id = f.next
		f.next++
	} else {
		f.seq[slot]++
		id = uint64(slot)<<sizeBucketBits | f.seq[slot]
	}
	f.ids[p], f.paths[id] = id, p
	return id
}

func (f *slottedTestFS) IDOf(p string, _ os.FileInfo) uint64 { return f.FileID(p) }

func (f *slottedTestFS) ChildID(dir string, info os.FileInfo) uint64 {
	if dir == "" {
		return f.FileID(info.Name())
	}
	return f.FileID(dir + "/" + info.Name())
}

func (f *slottedTestFS) OpenFile(p string, flag int, perm os.FileMode) (billy.File, error) {
	file, err := f.testFS.OpenFile(p, flag, perm)
	if err != nil || flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		return file, err
	}
	return &slottedTestFile{File: file, fs: f, path: p, slot: f.slotForPath(p)}, nil
}

type slottedTestFile struct {
	billy.File
	fs   *slottedTestFS
	path string
	slot uint16
}

func (f *slottedTestFile) Stat() (os.FileInfo, error) { return os.Stat(f.fs.host(f.path)) }

func (f *slottedTestFile) WriteAt(data []byte, off int64) (int, error) {
	f.fs.gateMu.Lock()
	gate := f.fs.gates[f.slot]
	fail := f.fs.failErr[f.slot]
	f.fs.gateMu.Unlock()
	if gate != nil {
		gate.entered <- string(data)
		<-gate.allow
	}
	if fail != nil {
		if errno := fail.Swap(0); errno != 0 {
			return 0, syscall.Errno(errno)
		}
	}
	return kept.WriteAt(f.File, data, off)
}

func (g *slotGate) waitEntered(t *testing.T) string {
	t.Helper()
	select {
	case s := <-g.entered:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("write never reached backend")
		return ""
	}
}

// TestWriteBehindCrossCheckoutIsolation proves that a blocked write-behind
// flush in checkout slot 1 never blocks LOOKUP, GETATTR, READ, CREATE,
// RENAME, READDIR, READDIRPLUS, REMOVE, or deferred WRITE on checkout slot 2.
func TestWriteBehindCrossCheckoutIsolation(t *testing.T) {
	fs := newSlottedTestFS(t)
	fs.registerSlot(t, "co1", 1)
	fs.registerSlot(t, "co2", 2)
	fs.write(t, "co1/a.o", "")
	fs.write(t, "co2/b.c", "int main(){}\n")
	fs.write(t, "co2/c.o", "")
	gate1 := fs.blockSlot(t, 1)

	s := &Server{FS: fs, NoSync: true, Concurrency: 16}
	addr := startServer(t, s)
	c1, c2 := dial(t, addr), dial(t, addr)
	_ = c1.nc.SetReadDeadline(time.Now().Add(4 * time.Second))
	_ = c2.nc.SetReadDeadline(time.Now().Add(4 * time.Second))

	aID := fs.FileID("co1/a.o")
	co2Dir := fs.FileID("co2")
	bID := fs.FileID("co2/b.c")
	cID := fs.FileID("co2/c.o")

	// Trigger a deferred write in checkout 1 and pin applyPending in slot 1.
	st, d := c1.v3call(v3GetAttr, func(e *encoder) { e.fh(aID, 0) })
	if st != stOK {
		t.Fatalf("GETATTR co1/a.o: %v", st)
	}
	post1 := rpcWriteAttrs(t, c1, aID, 0, "slot1-data", fattr3Of(d))
	if got := gate1.waitEntered(t); got != "slot1-data" {
		t.Fatalf("slot 1 applied %q", got)
	}

	// While slot 1's write-behind flush is blocked, every RPC on slot 2 must
	// complete promptly without waiting on slot 1.
	if st, _ := rpcLookup3(c2, co2Dir, "b.c"); st != stOK {
		t.Fatalf("LOOKUP co2/b.c blocked or failed: %v", st)
	}
	if st, _ := c2.v3call(v3GetAttr, func(e *encoder) { e.fh(bID, 0) }); st != stOK {
		t.Fatalf("GETATTR co2/b.c: %v", st)
	}
	if st, data, _ := c2.read3(bID, 0, 64); st != stOK || string(data) != "int main(){}\n" {
		t.Fatalf("READ co2/b.c: st=%v data=%q", st, data)
	}
	if st, _ := c2.v3call(v3Create, func(e *encoder) {
		e.fh(co2Dir, 0)
		e.str("tmp.o")
		e.u32(createUnchecked)
		encodeNoSattr3(e)
	}); st != stOK {
		t.Fatalf("CREATE co2/tmp.o: %v", st)
	}
	if st, _ := c2.v3call(v3Rename, func(e *encoder) {
		e.fh(co2Dir, 0)
		e.str("tmp.o")
		e.fh(co2Dir, 0)
		e.str("moved.o")
	}); st != stOK {
		t.Fatalf("RENAME co2/tmp.o: %v", st)
	}
	if st, _ := c2.v3call(v3ReadDir, func(e *encoder) {
		e.fh(co2Dir, 0)
		e.u64(0)
		e.u64(0)
		e.u32(4096)
	}); st != stOK {
		t.Fatalf("READDIR co2: %v", st)
	}
	if st, _ := c2.v3call(v3ReadDirPlus, func(e *encoder) {
		e.fh(co2Dir, 0)
		e.u64(0)
		e.u64(0)
		e.u32(4096)
		e.u32(8192)
	}); st != stOK {
		t.Fatalf("READDIRPLUS co2: %v", st)
	}
	if st, _ := c2.v3call(v3Remove, func(e *encoder) {
		e.fh(co2Dir, 0)
		e.str("moved.o")
	}); st != stOK {
		t.Fatalf("REMOVE co2/moved.o: %v", st)
	}

	// Deferred WRITE on slot 2 must still defer and flush independently while slot 1 is blocked.
	if st, _, _, _ := c2.write3(cID, 0, fileSync3, []byte("slot2-data")); st != stOK {
		t.Fatalf("WRITE co2/c.o: %v", st)
	}
	if st, data, _ := c2.read3(cID, 0, 64); st != stOK || string(data) != "slot2-data" {
		t.Fatalf("READ co2/c.o after write: st=%v data=%q", st, data)
	}

	// Release slot 1 and verify slot 1 linearizability.
	gate1.release()
	st, d = c1.v3call(v3GetAttr, func(e *encoder) { e.fh(aID, 0) })
	if st != stOK {
		t.Fatalf("GETATTR co1/a.o after release: %v", st)
	}
	if got := fattr3Of(d); got != post1 {
		t.Fatalf("co1/a.o GETATTR = %+v, want predicted %+v", got, post1)
	}
}

// TestLookupFastPathSameCheckoutAndLinearizability verifies that LOOKUP of an
// unmodified file in checkout 1 does not block on a pending write to another
// file in checkout 1, while LOOKUP of the written file itself waits for the
// write to apply and observes the post-write attributes.
func TestLookupFastPathSameCheckoutAndLinearizability(t *testing.T) {
	fs := newSlottedTestFS(t)
	fs.registerSlot(t, "co1", 1)
	fs.write(t, "co1/writing.o", "")
	fs.write(t, "co1/header.h", "#pragma once\n")
	gate1 := fs.blockSlot(t, 1)

	s := &Server{FS: fs, NoSync: true, Concurrency: 8}
	addr := startServer(t, s)
	writer, cHdr, cWritten := dial(t, addr), dial(t, addr), dial(t, addr)
	_ = writer.nc.SetReadDeadline(time.Now().Add(4 * time.Second))
	_ = cHdr.nc.SetReadDeadline(time.Now().Add(4 * time.Second))
	_ = cWritten.nc.SetReadDeadline(time.Now().Add(4 * time.Second))

	dirID := fs.FileID("co1")
	wID := fs.FileID("co1/writing.o")

	st, d := writer.v3call(v3GetAttr, func(e *encoder) { e.fh(wID, 0) })
	if st != stOK {
		t.Fatal(st)
	}
	post := rpcWriteAttrs(t, writer, wID, 0, "compiled", fattr3Of(d))
	if got := gate1.waitEntered(t); got != "compiled" {
		t.Fatalf("unexpected write %q", got)
	}

	// LOOKUP of an unrelated file in the SAME checkout completes immediately.
	st, hdrID := rpcLookup3(cHdr, dirID, "header.h")
	if st != stOK || hdrID != fs.FileID("co1/header.h") {
		t.Fatalf("LOOKUP co1/header.h: st=%v id=%d", st, hdrID)
	}

	// LOOKUP of the file with a pending write must wait until apply completes.
	cWritten.send(1, v3Lookup, func(e *encoder) {
		e.fh(dirID, 0)
		e.str("writing.o")
	})
	if xid, ok := cWritten.replyXID(15 * time.Millisecond); ok {
		t.Fatalf("LOOKUP %d returned before pending write applied", xid)
	}

	gate1.release()
	rep := cWritten.replies(1)[1]
	if gotID, _, ok := rep.fh(maxFH3); !ok || gotID != wID {
		t.Fatalf("LOOKUP handle: id=%d ok=%t, want %d", gotID, ok, wID)
	}
	gotAttr, ok := postOpOf(t, rep)
	if !ok || gotAttr != post {
		t.Fatalf("LOOKUP post_op_attr = %+v (ok=%t), want %+v", gotAttr, ok, post)
	}
}

// TestWriteBehindPerSlotQuiesceAndEpochIsolation verifies QuiesceSlot isolation,
// fault scoping, and that exclusions on slot B never perturb slot A's epochs or
// block slot A from deferring writes.
func TestWriteBehindPerSlotQuiesceAndEpochIsolation(t *testing.T) {
	fs := newSlottedTestFS(t)
	fs.registerSlot(t, "co1", 1)
	fs.registerSlot(t, "co2", 2)
	fs.write(t, "co1/a.o", "")
	fs.write(t, "co2/b.o", "")
	gate1 := fs.blockSlot(t, 1)

	logged := make(chan struct{}, 4)
	s := &Server{
		FS:          fs,
		NoSync:      true,
		Concurrency: 8,
		Logf:        func(string, ...any) { logged <- struct{}{} },
	}
	addr := startServer(t, s)
	c := dial(t, addr)
	_ = c.nc.SetReadDeadline(time.Now().Add(4 * time.Second))

	aID := fs.FileID("co1/a.o")
	bID := fs.FileID("co2/b.o")

	// Start a blocked deferred write on slot 1.
	if st, _, _, _ := c.write3(aID, 0, fileSync3, []byte("slot1")); st != stOK {
		t.Fatalf("WRITE co1/a.o: %v", st)
	}
	gate1.waitEntered(t)

	// QuiesceSlot(2) must succeed immediately even while slot 1 is blocked.
	resume2, err := s.QuiesceSlot(t.Context(), 2)
	if err != nil {
		t.Fatalf("QuiesceSlot(2): %v", err)
	}

	// Verify epoch isolation: excluding slot 2 and file bID must not change
	// slot 1's slotEpoch or aID's fileEpoch.
	q := &s.v3.writes
	sh1 := q.shard(1)
	sh1.mu.Lock()
	g1Before, s1Before := sh1.globalEpoch, sh1.slotEpoch
	f1Before := sh1.fileEpochs[writeStripe(aID)&(writeFileEpochs-1)]
	sh1.mu.Unlock()

	if err := q.excludeFile(context.Background(), bID); err != nil {
		t.Fatal(err)
	}
	q.allowFile(bID)
	resume2()

	sh1.mu.Lock()
	g1After, s1After := sh1.globalEpoch, sh1.slotEpoch
	f1After := sh1.fileEpochs[writeStripe(aID)&(writeFileEpochs-1)]
	sh1.mu.Unlock()
	if g1Before != g1After || s1Before != s1After || f1Before != f1After {
		t.Fatalf("slot 2 exclusion perturbed slot 1 epochs: (%d,%d,%d) -> (%d,%d,%d)",
			g1Before, s1Before, f1Before, g1After, s1After, f1After)
	}

	// Release slot 1 and inject an ENOSPC fault on slot 1.
	gate1.release()
	if resume1, err := s.QuiesceSlot(t.Context(), 1); err != nil {
		t.Fatalf("QuiesceSlot(1) drain: %v", err)
	} else {
		resume1()
	}

	fs.failSlot(1, syscall.ENOSPC)
	if st, _, _, _ := c.write3(aID, 0, fileSync3, []byte("fail1")); st != stOK {
		t.Fatalf("WRITE co1/a.o (fault): %v", st)
	}
	select {
	case <-logged:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred write fault not logged")
	}

	// Slot 2 quiesce must remain unaffected by slot 1's fault.
	if resume2, err := s.QuiesceSlot(t.Context(), 2); err != nil {
		t.Fatalf("QuiesceSlot(2) failed due to slot 1 fault: %v", err)
	} else {
		resume2()
	}

	// Both QuiesceSlot(1) and global Quiesce must report slot 1's fault.
	if resume1, err := s.QuiesceSlot(t.Context(), 1); err == nil {
		resume1()
		t.Fatal("QuiesceSlot(1) ignored slot 1 fault")
	}
	if resumeAll, err := s.Quiesce(t.Context()); err == nil {
		resumeAll()
		t.Fatal("global Quiesce ignored slot 1 fault")
	}

	// Consuming the fault via COMMIT restores both QuiesceSlot(1) and Quiesce.
	if st, _ := c.commit3(aID); st != stNoSpc {
		t.Fatalf("COMMIT co1/a.o = %v, want stNoSpc", st)
	}
	if resumeAll, err := s.Quiesce(t.Context()); err != nil {
		t.Fatalf("global Quiesce after fault consumption: %v", err)
	} else {
		resumeAll()
	}
}

// TestShardedReportedSizesConcurrencyAndInvariants validates the sharded
// maxReportedSizes + lock-free clientReportedSizes fast path under heavy
// multi-checkout concurrency (-race-clean) and checks monotonicity, truncate
// isolation, pending-resize blocking, rejection recovery, and O(1) retire.
func TestShardedReportedSizesConcurrencyAndInvariants(t *testing.T) {
	var m maxReportedSizes
	var c1, c2 clientReportedSizes

	id := (uint64(3) << sizeBucketBits) | 99

	// 1. Fast path: grow then steady-state check without touching cs.mu.
	if got := c1.check(&m, id, 4096, m.clock.Load()); got != sizeCurrent {
		t.Fatalf("initial grow: %v", got)
	}
	if got := c1.check(&m, id, 4096, m.clock.Load()); got != sizeCurrent {
		t.Fatalf("steady-state check: %v", got)
	}
	if got := c2.check(&m, id, 2048, m.clock.Load()); got != sizeShrank {
		t.Fatalf("unexpected shrink on c2: %v, want sizeShrank", got)
	}

	// 2. Pending resize on c1 must fence against in-flight lock-free check()
	// holders of ms.mu and hold back concurrent c1.check (both current-size
	// fast-path candidates and shrink candidates) until finish runs.
	ms := m.shard(id)
	ms.mu.RLock()
	beginDone := make(chan struct{})
	go func() {
		c1.begin(&m, id)
		close(beginDone)
	}()
	select {
	case <-beginDone:
		ms.mu.RUnlock()
		t.Fatal("begin returned while ms.mu.RLock was held")
	case <-time.After(10 * time.Millisecond):
	}
	ms.mu.RUnlock()
	select {
	case <-beginDone:
	case <-time.After(2 * time.Second):
		t.Fatal("begin did not complete after ms.mu.RUnlock")
	}

	sampledBeforeFinish := m.clock.Load()
	blockedFast := make(chan sizeCheck, 1)
	blockedShrink := make(chan sizeCheck, 1)
	go func() {
		blockedFast <- c1.check(&m, id, 4096, sampledBeforeFinish)
	}()
	go func() {
		blockedShrink <- c1.check(&m, id, 1024, sampledBeforeFinish)
	}()
	select {
	case got := <-blockedFast:
		t.Fatalf("fast-path check(4096) bypassed pending resize: %v", got)
	case got := <-blockedShrink:
		t.Fatalf("check(1024) bypassed pending resize: %v", got)
	case <-time.After(15 * time.Millisecond):
	}
	c1.finish(&m, id, 1024, true)
	if got := <-blockedFast; got != sizeRaced {
		t.Fatalf("fast-path check(4096) after pending finish = %v, want sizeRaced", got)
	}
	if got := <-blockedShrink; got != sizeRaced {
		t.Fatalf("check(1024) after pending finish = %v, want sizeRaced", got)
	}

	// 3. Truncate isolation: c1 accepts 1024 and intermediate grow 2048; c2 sees sizeShrank.
	if got := c1.check(&m, id, 1024, m.clock.Load()); got != sizeCurrent {
		t.Fatalf("c1 after truncate: %v", got)
	}
	if got := c2.check(&m, id, 1024, m.clock.Load()); got != sizeShrank {
		t.Fatalf("c2 saw c1's truncate as %v, want sizeShrank", got)
	}
	if got := c1.check(&m, id, 2048, m.clock.Load()); got != sizeCurrent {
		t.Fatalf("c1 grow within override: %v", got)
	}
	// Growing past maxReportedSizes clears c1's override and restores lock-free fast path.
	if got := c1.check(&m, id, 8192, m.clock.Load()); got != sizeCurrent {
		t.Fatalf("c1 grow past max: %v", got)
	}
	if active := c1.shards[sizeShardIndex(id)].active.Load(); active != 0 {
		t.Fatalf("c1 shard active = %d after surpassing max, want 0", active)
	}

	// 4. Rejected resize (accepted=false) restores active=0 and leaves max intact.
	c1.begin(&m, id)
	c1.finish(&m, id, 0, false)
	if active := c1.shards[sizeShardIndex(id)].active.Load(); active != 0 {
		t.Fatalf("c1 shard active = %d after rejected resize, want 0", active)
	}
	if got := m.load(id).size; got != 8192 {
		t.Fatalf("max size after rejected resize = %d, want 8192", got)
	}

	// 5. High-concurrency stress across 16 checkout slots with 2 connections.
	const (
		numSlots  = 16
		filesSlot = 64
		iters     = 200
	)
	var wg sync.WaitGroup
	var errCh = make(chan string, numSlots*2)

	for slot := uint64(1); slot <= numSlots; slot++ {
		wg.Add(2)
		go func(slot uint64) {
			defer wg.Done()
			base := slot << sizeBucketBits
			for iter := range iters {
				fid := base | uint64(iter%filesSlot+1)
				sz := uint64((iter + 1) * 128)
				sampled := m.clock.Load()
				got := c1.check(&m, fid, sz, sampled)
				if got == sizeShrank {
					errCh <- "monotone grower saw sizeShrank"
					return
				}
				// Re-check same size on fast path.
				if got2 := c1.check(&m, fid, sz, m.clock.Load()); got2 == sizeShrank {
					errCh <- "same-size recheck saw sizeShrank"
					return
				}
				if iter%25 == 0 {
					c1.begin(&m, fid)
					c1.finish(&m, fid, sz/2, iter%50 == 0)
				}
				if iter%40 == 0 {
					c1.check(&m, fid, sz+64, m.clock.Load())
				}
			}
		}(slot)

		go func(slot uint64) {
			defer wg.Done()
			base := slot << sizeBucketBits
			for iter := range iters {
				fid := base | uint64(iter%filesSlot+1)
				cur := m.load(fid).size
				sampled := m.clock.Load()
				got := c2.check(&m, fid, cur, sampled)
				if got != sizeCurrent && got != sizeRaced && got != sizeShrank {
					errCh <- "invalid sizeCheck value"
					return
				}
				if cur > 128 {
					// c2 never truncated fid; observing smaller size with fresh clock
					// must never return sizeCurrent.
					if got := c2.check(&m, fid, cur-64, m.clock.Load()); got == sizeCurrent {
						// Only legal if fid was concurrently forgotten/retired, which
						// does not happen to slots 1..numSlots during this phase.
						errCh <- "non-truncating client accepted shrunk size"
						return
					}
				}
			}
		}(slot)
	}

	// Concurrent forget + retireRange on a separate churn slot (slot 17).
	wg.Add(1)
	go func() {
		defer wg.Done()
		const mask = uint64(1)<<sizeBucketBits - 1
		churnFirst := uint64(17) << sizeBucketBits
		churnLast := churnFirst | mask
		for iter := range iters {
			fid := churnFirst | uint64(iter%32+1)
			c1.check(&m, fid, uint64(iter+1)*64, m.clock.Load())
			if iter%8 == 0 {
				m.forget(fid)
				c1.forget(fid)
			}
			if iter%32 == 0 {
				m.retireRange(churnFirst, churnLast)
				c1.retireRange(churnFirst, churnLast)
			}
		}
		m.retireRange(churnFirst, churnLast)
		c1.retireRange(churnFirst, churnLast)
	}()

	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
	if m.hasBucket(17) {
		t.Fatal("retired churn slot 17 bucket survived retireRange")
	}
	for slot := uint64(1); slot <= numSlots; slot++ {
		if !m.hasBucket(slot) {
			t.Fatalf("active slot %d bucket unexpectedly dropped", slot)
		}
	}
}

func rpcLookup3(c *rpcClient, dirID uint64, name string) (status, uint64) {
	st, d := c.v3call(v3Lookup, func(e *encoder) {
		e.fh(dirID, 0)
		e.str(name)
	})
	if st != stOK {
		return st, 0
	}
	id, _, ok := d.fh(maxFH3)
	if !ok {
		return stBadHandle, 0
	}
	return stOK, id
}

func encodeNoSattr3(e *encoder) {
	e.bool(false) // mode
	e.bool(false) // uid
	e.bool(false) // gid
	e.bool(false) // size
	e.u32(0)      // atime DONT_CHANGE
	e.u32(0)      // mtime DONT_CHANGE
}

// BenchmarkReportedSizesCheckParallel measures parallel check() throughput
// across 16 checkout slots on the lock-free client fast path and sharded max table.
func BenchmarkReportedSizesCheckParallel(b *testing.B) {
	const (
		numSlots  = 16
		filesSlot = 64
	)
	var m maxReportedSizes
	var client clientReportedSizes
	ids := make([]uint64, 0, numSlots*filesSlot)
	for slot := uint64(1); slot <= numSlots; slot++ {
		for f := uint64(1); f <= filesSlot; f++ {
			id := (slot << sizeBucketBits) | f
			ids = append(ids, id)
			client.check(&m, id, 4096, m.clock.Load())
		}
	}

	b.Run("steady_read", func(b *testing.B) {
		var worker atomic.Uint64
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			w := worker.Add(1)
			i := int(w*37) % len(ids)
			for pb.Next() {
				id := ids[i]
				i++
				if i == len(ids) {
					i = 0
				}
				if got := client.check(&m, id, 4096, m.clock.Load()); got != sizeCurrent {
					b.Fatalf("unexpected check result: %v", got)
				}
			}
		})
	})
}

// BenchmarkWriteBehindExcludeParallel measures parallel per-slot write-behind
// exclusion (GETATTR/READ file exclusion + LOOKUP slotActivity fast path)
// across 16 checkout slots.
func BenchmarkWriteBehindExcludeParallel(b *testing.B) {
	const numSlots = 16
	var q writeQueue

	b.Run("excludeFile", func(b *testing.B) {
		var worker atomic.Uint64
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			w := worker.Add(1)
			slot := (w % numSlots) + 1
			var seq uint64
			for pb.Next() {
				seq++
				id := (slot << sizeBucketBits) | ((seq & 63) + 1)
				_ = q.excludeFile(context.Background(), id)
				q.allowFile(id)
			}
		})
	})

	b.Run("lookupFastPath", func(b *testing.B) {
		var worker atomic.Uint64
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			w := worker.Add(1)
			slot := (w % numSlots) + 1
			id := (slot << sizeBucketBits) | 1
			for pb.Next() {
				applied, _ := q.slotActivity(slot)
				if q.needsLookupDrain(id, slot, applied) {
					b.Fatal("unexpected lookup drain")
				}
			}
		})
	})
}

type lookupRaceFS struct {
	*slottedTestFS
	target           string
	transientMtime   time.Time
	armLstat         atomic.Bool
	lstatEntered     chan struct{}
	allowLstat       chan struct{}
	lstatStated      chan struct{}
	allowLstatReturn chan struct{}
	armChtimes       atomic.Bool
	chtimesEntered   chan struct{}
	allowChtimes     chan struct{}
}

func (f *lookupRaceFS) Lstat(p string) (os.FileInfo, error) {
	if clean(p) == f.target && f.armLstat.CompareAndSwap(true, false) {
		close(f.lstatEntered)
		<-f.allowLstat
		info, err := f.slottedTestFS.Lstat(p)
		close(f.lstatStated)
		<-f.allowLstatReturn
		return info, err
	}
	return f.slottedTestFS.Lstat(p)
}

func (f *lookupRaceFS) Chtimes(p string, atime, mtime time.Time) error {
	if clean(p) == f.target && f.armChtimes.CompareAndSwap(true, false) {
		if err := os.Chtimes(f.host(p), f.transientMtime, f.transientMtime); err != nil {
			return err
		}
		close(f.chtimesEntered)
		<-f.allowChtimes
	}
	return f.slottedTestFS.Chtimes(p, atime, mtime)
}

// TestLookupFastPathCatchesMidLookupWrite verifies that a LOOKUP starting when
// a slot has zero pending writes never leaks a transient mid-applyPending mtime
// when a deferred overwrite starts during s.lookup — both when the write is
// still pending at needsLookupDrain and when it finishes applying before
// needsLookupDrain runs.
func TestLookupFastPathCatchesMidLookupWrite(t *testing.T) {
	for _, tc := range []struct {
		name            string
		finishBeforeRet bool
	}{
		{name: "in_flight", finishBeforeRet: false},
		{name: "completed_during_lookup", finishBeforeRet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := newSlottedTestFS(t)
			base.registerSlot(t, "co1", 1)
			base.write(t, "co1/target.o", "old!")

			var onceLstat, onceLstatRet, onceChtimes sync.Once
			fs := &lookupRaceFS{
				slottedTestFS:    base,
				target:           "co1/target.o",
				transientMtime:   time.Unix(1_700_000_000, 0),
				lstatEntered:     make(chan struct{}),
				allowLstat:       make(chan struct{}),
				lstatStated:      make(chan struct{}),
				allowLstatReturn: make(chan struct{}),
				chtimesEntered:   make(chan struct{}),
				allowChtimes:     make(chan struct{}),
			}
			releaseAll := func() {
				onceLstat.Do(func() { close(fs.allowLstat) })
				onceLstatRet.Do(func() { close(fs.allowLstatReturn) })
				onceChtimes.Do(func() { close(fs.allowChtimes) })
			}
			t.Cleanup(releaseAll)

			s := &Server{FS: fs, NoSync: true, Concurrency: 8}
			addr := startServer(t, s)
			writer, cLookup := dial(t, addr), dial(t, addr)
			_ = writer.nc.SetReadDeadline(time.Now().Add(4 * time.Second))
			_ = cLookup.nc.SetReadDeadline(time.Now().Add(4 * time.Second))

			dirID := fs.FileID("co1")
			wID := fs.FileID("co1/target.o")

			st, d := writer.v3call(v3GetAttr, func(e *encoder) { e.fh(wID, 0) })
			if st != stOK {
				t.Fatalf("GETATTR co1/target.o: %v", st)
			}
			pre := fattr3Of(d)

			// Start LOOKUP while slot 1 is completely idle (pending == 0).
			fs.armLstat.Store(true)
			cLookup.send(1, v3Lookup, func(e *encoder) {
				e.fh(dirID, 0)
				e.str("target.o")
			})
			select {
			case <-fs.lstatEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("LOOKUP never reached Lstat")
			}

			// While LOOKUP is paused after slotActivity(dirSlot), perform a
			// deferred overwrite and pause applyPending between WriteAt and Chtimes.
			fs.armChtimes.Store(true)
			post := rpcWriteAttrs(t, writer, wID, 0, "new!", pre)
			select {
			case <-fs.chtimesEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("applyPending never reached Chtimes")
			}

			// Let LOOKUP's first Lstat observe the transient mid-applyPending mtime.
			onceLstat.Do(func() { close(fs.allowLstat) })
			select {
			case <-fs.lstatStated:
			case <-time.After(2 * time.Second):
				t.Fatal("Lstat did not complete")
			}

			if tc.finishBeforeRet {
				// Let applyPending finish completely (sh.pending returns to 0,
				// sh.applied increments) before Lstat returns its stale info.
				onceChtimes.Do(func() { close(fs.allowChtimes) })
				resume, err := s.QuiesceSlot(t.Context(), 1)
				if err != nil {
					t.Fatalf("QuiesceSlot(1): %v", err)
				}
				resume()
				onceLstatRet.Do(func() { close(fs.allowLstatReturn) })
			} else {
				// Return the stale info while applyPending is still paused;
				// LOOKUP must drain rather than replying with transientMtime.
				onceLstatRet.Do(func() { close(fs.allowLstatReturn) })
				if xid, ok := cLookup.replyXID(15 * time.Millisecond); ok {
					t.Fatalf("LOOKUP %d replied before Chtimes completed", xid)
				}
				onceChtimes.Do(func() { close(fs.allowChtimes) })
			}

			rep := cLookup.replies(1)[1]
			if gotID, _, ok := rep.fh(maxFH3); !ok || gotID != wID {
				t.Fatalf("LOOKUP handle: id=%d ok=%t, want %d", gotID, ok, wID)
			}
			gotAttr, ok := postOpOf(t, rep)
			if !ok || gotAttr != post {
				t.Fatalf("LOOKUP post_op_attr = %+v (ok=%t), want %+v", gotAttr, ok, post)
			}
		})
	}
}

// TestExcludeV3RenameZeroAlloc verifies that excludeV3 skips the RENAME source
// name with d.opaque without allocating and acquires holds for both slots.
func TestExcludeV3RenameZeroAlloc(t *testing.T) {
	var q writeQueue
	fromDir := (uint64(1) << sizeBucketBits) | 1
	toDir := (uint64(2) << sizeBucketBits) | 1

	var enc encoder
	enc.fh(fromDir, 0)
	enc.str("source-file-name.o")
	enc.fh(toDir, 0)
	enc.str("dest-file-name.o")
	args := append([]byte(nil), enc.buf...)

	ctx := context.Background()
	h := q.excludeV3(ctx, v3Rename, decoder{buf: args})
	if h.kind != holdSlots || h.a != 1 || h.b != 2 {
		t.Fatalf("excludeV3(v3Rename) hold = %+v, want {holdSlots 1 2}", h)
	}
	q.releaseHold(h)

	allocs := testing.AllocsPerRun(200, func() {
		hold := q.excludeV3(ctx, v3Rename, decoder{buf: args})
		q.releaseHold(hold)
	})
	if allocs != 0 {
		t.Fatalf("excludeV3(v3Rename) allocated %.1f allocs/op, want 0", allocs)
	}
}
