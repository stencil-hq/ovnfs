package nfs

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/stencil-hq/ovnfs/internal/kept"
)

// writeBudget bounds the capacity of all queued and in-flight data together.
const writeBudget = 8 << 20

// maxWriteRanges bounds buffered metadata even for scattered one-byte writes.
const maxWriteRanges = writeBudget / 512

// writeChunk leaves room to join adjacent requests without recopying old data.
const writeChunk = 16 << 10

// writeDelay collects a short burst after the first reply, not after the last.
const writeDelay = time.Millisecond

// writeSlotShards partitions write-behind state by checkout slot so checkouts
// neither serialize on one mutex nor disturb each other's exclusion epochs.
const (
	writeSlotShards = 64 // power of 2
	writeFileEpochs = 16 // power of 2
)

// slotOf returns the checkout slot encoded in id (0 for the virtual root or
// backends that do not pack checkout slots).
func slotOf(id uint64) uint64 { return id >> sizeBucketBits }

// writeStripe mixes both slot and identity bits so distinct checkouts writing
// the same base file do not alias on the same writer or epoch stripe.
func writeStripe(id uint64) uint64 { return id ^ (id >> 32) ^ (id >> sizeBucketBits) }

// writeQueue owns acknowledged bytes until applied. Its locks never cover IO.
type writeQueue struct {
	shards  [writeSlotShards]writeShard
	bytes   atomic.Int64
	ranges  atomic.Int64
	limit   int
	writers [64]sync.Mutex // serialize concurrent opens and backpressure writes of an id
}

// writeShard owns the deferred writes, faults, holds and epochs for checkout
// slots hashing to one shard.
type writeShard struct {
	pending     atomic.Int32  // active pending files in this shard
	applied     atomic.Uint64 // incremented when a pending file finishes applying, before pending--
	hasFault    atomic.Bool   // mirrors len(faults) != 0 under mu
	mu          sync.Mutex
	files       map[uint64]*pendingFile
	faults      map[uint64]error
	slotHolds   map[uint64]int // exact checkout slot -> hold count (slot != 0)
	fileHolds   map[uint64]int // exact file id -> hold count
	globalHolds int            // active global exclusions on this shard
	globalEpoch uint64         // incremented on global exclusion
	slotEpoch   uint64         // incremented on slot exclusion
	fileEpochs  [writeFileEpochs]uint64
	_           [40]byte // pad to 256 bytes to avoid false sharing across shards
}

func (q *writeQueue) shard(slot uint64) *writeShard {
	return &q.shards[slot&(writeSlotShards-1)]
}

func (sh *writeShard) blockedLocked(slot, id uint64) bool {
	return sh.globalHolds != 0 || sh.slotHolds[slot] != 0 || sh.fileHolds[id] != 0
}

// pendingFile pins its writer until every queued range has reached it.
type pendingFile struct {
	shard      *writeShard
	file       billy.File
	release    func()
	path       string
	gen        uint64
	post       attrs
	runs       []writeRange
	spare      []byte // tail of the last slab, shared even by discontiguous ranges
	charge     int    // total capacity of the slabs backing runs
	done       chan struct{}
	timer      *time.Timer
	running    bool
	hurry      bool // a waiter needs these bytes now, not at the end of writeDelay
	unanswered int
}

// writeRange is one contiguous run of writes in request order.
type writeRange struct {
	off  int64
	data []byte
}

func (q *writeQueue) reserveRange() bool {
	for {
		cur := q.ranges.Load()
		if cur >= maxWriteRanges {
			return false
		}
		if q.ranges.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (q *writeQueue) reserveBytes(n int) bool {
	limit := int64(q.limit)
	if limit == 0 {
		limit = writeBudget
	}
	need := int64(n)
	for {
		cur := q.bytes.Load()
		if need > limit-cur {
			return false
		}
		if q.bytes.CompareAndSwap(cur, cur+need) {
			return true
		}
	}
}

// appendLocked owns data before its RPC buffer goes back to the pool. The
// capacity, not the length, is charged, including while apply is in flight.
func (q *writeQueue) appendLocked(f *pendingFile, off int64, data []byte) bool {
	if len(f.spare) >= len(data) && len(f.runs) != 0 {
		last := &f.runs[len(f.runs)-1]
		if last.off+int64(len(last.data)) == off {
			last.data = append(last.data, data...)
			f.spare = f.spare[len(data):]
			return true
		}
	}
	if !q.reserveRange() {
		return false
	}
	if len(f.spare) < len(data) {
		n := max(len(data), writeChunk)
		if !q.reserveBytes(n) {
			q.ranges.Add(-1)
			return false
		}
		f.spare = make([]byte, n)
		f.charge += n
	}
	part := f.spare[:len(data)]
	copy(part, data)
	f.runs = append(f.runs, writeRange{off, part})
	f.spare = f.spare[len(data):]
	return true
}

// predict publishes only fields NFS derives from a regular write: used is
// size, and atime, ctime and NFSv4 change all derive from this same mtime.
func (f *pendingFile) predict(off int64, n int) (pre, post attrs) {
	pre = f.post
	f.post.size = max(pre.size, uint64(off)+uint64(n))
	now := time.Now().Truncate(time.Microsecond)
	if now.Equal(pre.mtime) {
		now = now.Add(time.Microsecond)
	}
	f.post.mtime = now
	f.unanswered++
	return pre, f.post
}

// answered makes the buffered bytes eligible to apply only after sending their reply.
func (s *Server) answered(f *pendingFile) {
	sh := f.shard
	sh.mu.Lock()
	f.unanswered--
	if f.unanswered == 0 && !f.running && f.timer == nil {
		delay := writeDelay
		if f.hurry {
			delay = 0
		}
		f.timer = time.AfterFunc(delay, func() { s.applyPending(f) })
	}
	sh.mu.Unlock()
}

// applyPending drains one pinned writer, leaving later arrivals ordered behind
// the batch in progress. Once a range fails, none of its successors is applied.
func (s *Server) applyPending(f *pendingFile) {
	q := &s.v3.writes
	sh := f.shard
	sh.mu.Lock()
	f.timer = nil
	f.running = true
	for {
		if f.unanswered != 0 || len(f.runs) == 0 {
			f.running = false
			if f.unanswered != 0 {
				sh.mu.Unlock()
				return
			}
			delete(sh.files, f.post.fileid)
			sh.applied.Add(1)
			sh.pending.Add(-1)
			close(f.done)
			sh.mu.Unlock()
			f.release()
			return
		}
		runs, charge, mtime := f.runs, f.charge, f.post.mtime
		f.runs, f.spare, f.charge = nil, nil, 0
		sh.mu.Unlock()
		var err error
		for _, r := range runs {
			if err == nil {
				var n int
				n, err = kept.WriteAt(f.file, r.data, r.off)
				if n == 0 && errors.Is(err, syscall.ESTALE) {
					var replacement billy.File
					var release func()
					replacement, release, f.path, _, err = s.reopenWriter(f.post.fileid, f.gen)
					if err == nil {
						f.release()
						f.file, f.release = replacement, release
						n, err = kept.WriteAt(f.file, r.data, r.off)
					}
				}
				if err == nil && n != len(r.data) {
					err = io.ErrShortWrite
				}
			}
		}
		if err == nil {
			// Resolution of the RPC's original path could predate a rename.
			// No namespace mutation can start now until this worker drains.
			if p, _, live := s.resolve(f.post.fileid, f.gen); live {
				err = s.FS.Chtimes(p, mtime, mtime)
			} else {
				err = syscall.ESTALE
			}
		}
		sh.mu.Lock()
		q.bytes.Add(-int64(charge))
		q.ranges.Add(-int64(len(runs)))
		if err != nil {
			if sh.faults == nil {
				sh.faults = make(map[uint64]error)
			}
			sh.faults[f.post.fileid] = err
			sh.hasFault.Store(true)
			q.bytes.Add(-int64(f.charge))
			q.ranges.Add(-int64(len(f.runs)))
			f.runs, f.spare, f.charge = nil, nil, 0
			delete(sh.files, f.post.fileid)
			sh.applied.Add(1)
			sh.pending.Add(-1)
			close(f.done)
			// An already accepted WRITE may still be sending its reply. Leave
			// running set so its completion cannot start a second worker.
			sh.mu.Unlock()
			f.release()
			logf := s.Logf
			if logf == nil {
				logf = log.Printf
			}
			logf("nfs: deferred WRITE to %q failed: %v", f.path, err)
			return
		}
	}
}

// expediteLocked skips the batching window once anything needs the bytes.
func (f *pendingFile) expediteLocked() {
	f.hurry = true
	if f.timer != nil && f.timer.Stop() {
		f.timer.Reset(0)
	}
}

// slotActivity snapshots the shard's apply counter and whether any deferred
// write is currently pending in slot's shard. Reading applied before pending
// pairs with applyPending incrementing applied before decrementing pending:
// seeing pending == 0 guarantees every prior write in this slot is on disk.
func (q *writeQueue) slotActivity(slot uint64) (applied uint64, hasPending bool) {
	sh := q.shard(slot)
	applied = sh.applied.Load()
	hasPending = sh.pending.Load() > 0
	return applied, hasPending
}

// needsLookupDrain reports whether file id may have had an unapplied write
// during a LOOKUP that started after appliedBefore.
// Reading pending before applied pairs with applyPending incrementing applied
// before decrementing pending: seeing pending == 0 with an unchanged applied
// counter guarantees no write in slot's shard was in flight or completed
// during the LOOKUP.
func (q *writeQueue) needsLookupDrain(id, slot, appliedBefore uint64) bool {
	sh := q.shard(slot)
	pendingNow := sh.pending.Load() > 0
	if sh.applied.Load() != appliedBefore {
		return true
	}
	if !pendingNow {
		return false
	}
	sh.mu.Lock()
	_, pending := sh.files[id]
	changed := sh.applied.Load() != appliedBefore
	sh.mu.Unlock()
	return pending || changed
}

// holdKind names the scope acquired by excludeV3 without allocating a closure.
type holdKind uint8

const (
	holdNone holdKind = iota
	holdFile
	holdSlot
	holdSlots
	holdAll
)

// writeHold records a write-behind exclusion to release once an RPC finishes.
type writeHold struct {
	kind holdKind
	a, b uint64
}

// excludeV3 scopes write-behind exclusion to the handle or checkout slot(s)
// an NFSv3 procedure can observe or mutate.
func (q *writeQueue) excludeV3(ctx context.Context, proc uint32, d decoder) writeHold {
	switch proc {
	case v3GetAttr, v3SetAttr, v3Read, v3Readlink, v3Access, v3Commit, v3PathConf, v3FSStat, v3FSInfo:
		id, _, ok := d.fh(maxFH3)
		if d.err != nil || !ok || id == 0 {
			return writeHold{}
		}
		if q.excludeFile(ctx, id) != nil {
			return writeHold{}
		}
		return writeHold{kind: holdFile, a: id}

	case v3Create, v3Mkdir, v3Symlink, v3Mknod, v3Remove, v3Rmdir, v3ReadDir, v3ReadDirPlus:
		id, _, ok := d.fh(maxFH3)
		if d.err != nil || !ok || id == 0 {
			return writeHold{}
		}
		if slot := slotOf(id); slot != 0 {
			if q.excludeSlot(ctx, slot) != nil {
				return writeHold{}
			}
			return writeHold{kind: holdSlot, a: slot}
		}
		if q.excludeAll(ctx) != nil {
			return writeHold{}
		}
		return writeHold{kind: holdAll}

	case v3Rename:
		fromID, _, fromOK := d.fh(maxFH3)
		_ = d.opaque(maxPath3)
		toID, _, toOK := d.fh(maxFH3)
		if d.err != nil || !fromOK || !toOK || fromID == 0 || toID == 0 {
			return writeHold{}
		}
		return q.excludeTwoSlots(ctx, slotOf(fromID), slotOf(toID))

	case v3Link:
		fileID, _, fileOK := d.fh(maxFH3)
		dirID, _, dirOK := d.fh(maxFH3)
		if d.err != nil || !fileOK || !dirOK || fileID == 0 || dirID == 0 {
			return writeHold{}
		}
		return q.excludeTwoSlots(ctx, slotOf(fileID), slotOf(dirID))

	default:
		if q.excludeAll(ctx) != nil {
			return writeHold{}
		}
		return writeHold{kind: holdAll}
	}
}

func (q *writeQueue) excludeTwoSlots(ctx context.Context, s1, s2 uint64) writeHold {
	if s1 == 0 || s2 == 0 {
		if q.excludeAll(ctx) != nil {
			return writeHold{}
		}
		return writeHold{kind: holdAll}
	}
	if s1 == s2 {
		if q.excludeSlot(ctx, s1) != nil {
			return writeHold{}
		}
		return writeHold{kind: holdSlot, a: s1}
	}
	if s1 > s2 {
		s1, s2 = s2, s1
	}
	if q.excludeSlot(ctx, s1) != nil {
		return writeHold{}
	}
	if q.excludeSlot(ctx, s2) != nil {
		q.allowSlot(s1)
		return writeHold{}
	}
	return writeHold{kind: holdSlots, a: s1, b: s2}
}

func (q *writeQueue) releaseHold(h writeHold) {
	switch h.kind {
	case holdFile:
		q.allowFile(h.a)
	case holdSlot:
		q.allowSlot(h.a)
	case holdSlots:
		q.allowSlot(h.a)
		q.allowSlot(h.b)
	case holdAll:
		q.allowAll()
	}
}

// exclude drains prior writes and prevents new deferrals until release. Zero
// excludes every slot; a nonzero id excludes just that file.
func (q *writeQueue) exclude(ctx context.Context, id uint64) error {
	if id == 0 {
		return q.excludeAll(ctx)
	}
	return q.excludeFile(ctx, id)
}

// allow releases an exclusion acquired with exclude.
func (q *writeQueue) allow(id uint64) {
	if id == 0 {
		q.allowAll()
		return
	}
	q.allowFile(id)
}

// excludeFile drains pending writes of id and blocks new deferrals of id only.
func (q *writeQueue) excludeFile(ctx context.Context, id uint64) error {
	sh := q.shard(slotOf(id))
	sh.mu.Lock()
	if sh.fileHolds == nil {
		sh.fileHolds = make(map[uint64]int)
	}
	sh.fileHolds[id]++
	sh.fileEpochs[writeStripe(id)&(writeFileEpochs-1)]++
	var done chan struct{}
	if f := sh.files[id]; f != nil {
		f.expediteLocked()
		done = f.done
	}
	sh.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			q.allowFile(id)
			return ctx.Err()
		}
	}
	return nil
}

// allowFile releases a single-file exclusion.
func (q *writeQueue) allowFile(id uint64) {
	sh := q.shard(slotOf(id))
	sh.mu.Lock()
	if n := sh.fileHolds[id]; n <= 1 {
		delete(sh.fileHolds, id)
	} else {
		sh.fileHolds[id] = n - 1
	}
	sh.mu.Unlock()
}

// excludeSlot drains pending writes belonging to checkout slot (slot != 0)
// and prevents new deferrals in that slot without disturbing other slots.
func (q *writeQueue) excludeSlot(ctx context.Context, slot uint64) error {
	if slot == 0 {
		return q.excludeAll(ctx)
	}
	sh := q.shard(slot)
	sh.mu.Lock()
	if sh.slotHolds == nil {
		sh.slotHolds = make(map[uint64]int)
	}
	sh.slotHolds[slot]++
	sh.slotEpoch++
	var wait []chan struct{}
	for fid, f := range sh.files {
		if slotOf(fid) == slot {
			f.expediteLocked()
			wait = append(wait, f.done)
		}
	}
	sh.mu.Unlock()
	for _, done := range wait {
		select {
		case <-done:
		case <-ctx.Done():
			q.allowSlot(slot)
			return ctx.Err()
		}
	}
	return nil
}

// allowSlot releases a checkout-slot exclusion.
func (q *writeQueue) allowSlot(slot uint64) {
	if slot == 0 {
		q.allowAll()
		return
	}
	sh := q.shard(slot)
	sh.mu.Lock()
	if n := sh.slotHolds[slot]; n <= 1 {
		delete(sh.slotHolds, slot)
	} else {
		sh.slotHolds[slot] = n - 1
	}
	sh.mu.Unlock()
}

// excludeAll drains pending writes across every slot and prevents new
// deferrals globally until allowAll.
func (q *writeQueue) excludeAll(ctx context.Context) error {
	var wait []chan struct{}
	for i := range q.shards {
		sh := &q.shards[i]
		sh.mu.Lock()
		sh.globalHolds++
		sh.globalEpoch++
		for _, f := range sh.files {
			f.expediteLocked()
			wait = append(wait, f.done)
		}
		sh.mu.Unlock()
	}
	for _, done := range wait {
		select {
		case <-done:
		case <-ctx.Done():
			q.allowAll()
			return ctx.Err()
		}
	}
	return nil
}

// allowAll releases a global exclusion across every shard.
func (q *writeQueue) allowAll() {
	for i := range q.shards {
		sh := &q.shards[i]
		sh.mu.Lock()
		sh.globalHolds--
		sh.mu.Unlock()
	}
}

// Quiesce excludes write-behind through a direct checkout operation. A failed
// apply fails the barrier too, without consuming the client's pending error.
func (s *Server) Quiesce(ctx context.Context) (func(), error) {
	q := &s.v3.writes
	if err := q.excludeAll(ctx); err != nil {
		return nil, err
	}
	var err error
	for i := range q.shards {
		sh := &q.shards[i]
		if !sh.hasFault.Load() {
			continue
		}
		sh.mu.Lock()
		for _, fault := range sh.faults {
			err = fault
			break
		}
		sh.mu.Unlock()
		if err != nil {
			break
		}
	}
	if err != nil {
		q.allowAll()
		return nil, err
	}
	return q.allowAll, nil
}

// QuiesceSlot excludes write-behind for one checkout slot without draining or
// blocking unrelated checkouts. Slot zero falls back to [Server.Quiesce].
func (s *Server) QuiesceSlot(ctx context.Context, slot uint16) (func(), error) {
	if slot == 0 {
		return s.Quiesce(ctx)
	}
	q := &s.v3.writes
	sl := uint64(slot)
	if err := q.excludeSlot(ctx, sl); err != nil {
		return nil, err
	}
	var err error
	sh := q.shard(sl)
	if sh.hasFault.Load() {
		sh.mu.Lock()
		for fid, fault := range sh.faults {
			if slotOf(fid) == sl {
				err = fault
				break
			}
		}
		sh.mu.Unlock()
	}
	if err != nil {
		q.allowSlot(sl)
		return nil, err
	}
	return func() { q.allowSlot(sl) }, nil
}

// hasFaults makes a v4 unlink identify even a non-delegated file so its last
// name cannot disappear leaving a permanent, undeliverable checkout error.
func (q *writeQueue) hasFaults() bool {
	for i := range q.shards {
		if q.shards[i].hasFault.Load() {
			return true
		}
	}
	return false
}

// forgetGoneFault keeps a late error through removal of a hard-link alias,
// but releases it when no client can WRITE or COMMIT the id any more.
func (s *Server) forgetGoneFault(id uint64) {
	if s.NoSync && s.v3.writes.readFault(id) != nil {
		if _, live := s.FS.Path(id, s.FS.Generation(id)); !live {
			s.v3.writes.takeFault(id)
		}
	}
}

// readFault refuses to serve incomplete data or retire a handle over the
// resulting size regression before its writer can receive the late error.
func (q *writeQueue) readFault(id uint64) error {
	sh := q.shard(slotOf(id))
	if !sh.hasFault.Load() {
		return nil
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.faults[id]
}

// takeFault delivers a late error once, to the next WRITE or COMMIT of the file.
func (q *writeQueue) takeFault(id uint64) error {
	sh := q.shard(slotOf(id))
	if !sh.hasFault.Load() {
		return nil
	}
	sh.mu.Lock()
	err := sh.faults[id]
	if err != nil {
		delete(sh.faults, id)
		sh.hasFault.Store(len(sh.faults) != 0)
	}
	sh.mu.Unlock()
	return err
}

// retireFaults drops any undelivered deferred-write errors in [first, last].
func (q *writeQueue) retireFaults(first, last uint64) {
	if first > last {
		return
	}
	firstSlot, lastSlot := slotOf(first), slotOf(last)
	if lastSlot-firstSlot < writeSlotShards {
		for slot := firstSlot; slot <= lastSlot; slot++ {
			q.retireShardFaults(q.shard(slot), first, last)
		}
		return
	}
	for i := range q.shards {
		q.retireShardFaults(&q.shards[i], first, last)
	}
}

func (q *writeQueue) retireShardFaults(sh *writeShard, first, last uint64) {
	if !sh.hasFault.Load() {
		return
	}
	sh.mu.Lock()
	for id := range sh.faults {
		if first <= id && id <= last {
			delete(sh.faults, id)
		}
	}
	sh.hasFault.Store(len(sh.faults) != 0)
	sh.mu.Unlock()
}

// writer3 checks a new writer against the handle and pins it across an apply.
// The cold-path lstat rejects symlinks, devices and FIFOs before opening them.
func (s *Server) writer3(id, gen uint64, p string) (billy.File, func(), string, attrs, error) {
	f, release := s.v3.kept.Borrow(keptKey{id: id, path: p})
	if f == nil {
		at, info, err := s.describe(id, gen, p)
		if err != nil {
			return nil, nil, p, attrs{}, err
		}
		if !info.Mode().IsRegular() {
			return nil, nil, p, attrs{}, syscall.EINVAL
		}
		f, p, info, err = s.openHandle(id, gen, at, os.O_WRONLY)
		if err == nil {
			release, err = s.v3.kept.Adopt(keptKey{id: id, path: p}, f)
			if err != nil {
				release()
				return nil, nil, p, attrs{}, err
			}
			return f, release, p, attrsOf(id, info), nil
		}
		if errors.Is(err, os.ErrPermission) {
			f, release = s.v3.kept.Borrow(keptKey{id: id})
		}
		if f == nil {
			return nil, nil, at, attrs{}, err
		}
		p = at
	}
	a, err := s.writerAttrs(id, p, f)
	if err != nil {
		release()
		return nil, nil, p, attrs{}, err
	}
	return f, release, p, a, nil
}

// reopenWriter follows the still-live identity after a freeze splits a hard
// link. A pinned stale writer is dropped, not closed underneath its borrower.
func (s *Server) reopenWriter(id, gen uint64) (billy.File, func(), string, attrs, error) {
	s.v3.kept.DropFunc(func(k keptKey) bool { return k.id == id })
	p, err := s.relocate(id, gen)
	if err != nil {
		return nil, nil, p, attrs{}, err
	}
	return s.writer3(id, gen, p)
}

// writerAttrs uses a path only for billy backends without descriptor stat.
func (s *Server) writerAttrs(id uint64, p string, f billy.File) (attrs, error) {
	a, err := s.fileAttrs(id, f)
	if errors.Is(err, billy.ErrNotSupported) {
		return s.stat(id, p)
	}
	return a, err
}

// writeResult keeps the WCC pair and pin associated with one WRITE reply.
type writeResult struct {
	pre, post attrs
	count     int
	pending   *pendingFile
}

// writeAt3 appends to a pinned writer's queue, or applies synchronously when
// durability, cache exclusion, a set-ID mode, or buffer pressure requires it.
func (s *Server) writeAt3(id, gen uint64, p string, data []byte, off int64, stable bool) (r writeResult, err error) {
	q := &s.v3.writes
	slot := slotOf(id)
	stripe := writeStripe(id)
	var sh *writeShard
	var gEpoch, sEpoch, fEpoch uint64
	deferOK := s.NoSync && len(data) != 0
	if s.NoSync {
		sh = q.shard(slot)
		guard := &q.writers[stripe%uint64(len(q.writers))]
		guard.Lock()
		defer guard.Unlock()
		sh.mu.Lock()
		gEpoch = sh.globalEpoch
		sEpoch = sh.slotEpoch
		fEpoch = sh.fileEpochs[stripe&(writeFileEpochs-1)]
		deferOK = deferOK && !sh.blockedLocked(slot, id)
		if f := sh.files[id]; f != nil {
			if deferOK && q.appendLocked(f, off, data) {
				r.pre, r.post = f.predict(off, len(data))
				sh.mu.Unlock()
				r.count, r.pending = len(data), f
				return r, nil
			}
			f.expediteLocked()
			sh.mu.Unlock()
			<-f.done
			// This write crossed the cap or a barrier. Even if room just
			// reopened, it pays the cost rather than enqueueing again.
			deferOK = false
		} else {
			sh.mu.Unlock()
		}
		if err := q.takeFault(id); err != nil {
			return r, err
		}
	}
	f, release, at, pre, err := s.writer3(id, gen, p)
	if errors.Is(err, syscall.ESTALE) {
		f, release, at, pre, err = s.reopenWriter(id, gen)
	}
	if err != nil {
		return r, err
	}
	if deferOK && pre.mode&06000 == 0 {
		sh.mu.Lock()
		if gEpoch == sh.globalEpoch &&
			sEpoch == sh.slotEpoch &&
			fEpoch == sh.fileEpochs[stripe&(writeFileEpochs-1)] &&
			!sh.blockedLocked(slot, id) {
			file := &pendingFile{shard: sh, file: f, release: release, path: at, gen: gen, post: pre}
			if q.appendLocked(file, off, data) {
				file.done = make(chan struct{})
				if sh.files == nil {
					sh.files = make(map[uint64]*pendingFile)
				}
				sh.files[id] = file
				sh.pending.Add(1)
				r.pre, r.post = file.predict(off, len(data))
				r.count, r.pending = len(data), file
				sh.mu.Unlock()
				return r, nil
			}
		}
		sh.mu.Unlock()
	}
	r.pre = pre
	r.count, err = kept.WriteAt(f, data, off)
	if r.count == 0 && errors.Is(err, syscall.ESTALE) {
		release()
		f, release, at, r.pre, err = s.reopenWriter(id, gen)
		if err != nil {
			return r, err
		}
		r.count, err = kept.WriteAt(f, data, off)
	}
	defer release()
	if err == nil && stable {
		err = s.FS.SyncFile(at, id, gen, f)
	}
	if err == nil {
		r.post, _ = s.writerAttrs(id, at, f)
	} // optional WCC post-op attributes
	return r, err
}
