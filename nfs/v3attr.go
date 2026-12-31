package nfs

import (
	"errors"
	"maps"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/stencil-hq/ovnfs/internal/ident"
	"github.com/stencil-hq/ovnfs/internal/unixstat"
)

// sizeBucketBits groups file ids into buckets aligned with checkout slots
// (export's slot<<ident.Bits | identity), so retiring a checkout drops its
// whole size table in O(1) and releases the map memory to the GC.
const sizeBucketBits = ident.Bits

// sizeShards is the fixed power-of-2 shard count for maxReportedSizes and
// clientReportedSizes so concurrent checkouts do not contend on one lock.
const sizeShards = 64

// sizeShardIndex mixes checkout slot bits and entry identity bits so distinct
// checkouts accessing the same base file and parallel workers inside one
// checkout spread uniformly across all shards.
func sizeShardIndex(id uint64) uint64 {
	h := id ^ (id >> sizeBucketBits)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h & (sizeShards - 1)
}

// maxReportedSizes keeps a reconnect from forgetting a size another
// connection has already reported. A file's size never decreases until
// retire, after which clients see the file through new handles and its
// history starts afresh.
type maxReportedSizes struct {
	clock  atomic.Uint64
	_      [120]byte // keep clock on its own cache line away from shards[0]
	shards [sizeShards]maxSizeShard
}

type maxSizeShard struct {
	mu      sync.RWMutex
	retire  sync.Mutex // serializes generation changes, never held on a normal stat
	buckets map[uint64]*sizeBucket
	_       [88]byte // pad to 128 bytes to prevent false sharing across shards
}

type sizeBucket struct {
	entries map[uint64]reportedSize
	peak    int
}

type reportedSize struct {
	size, epoch uint64
	changed     uint64 // clock at the last change in the size clients may be told
}

func (m *maxReportedSizes) shard(id uint64) *maxSizeShard {
	return &m.shards[sizeShardIndex(id)]
}

// load returns id's recorded size fence safely from any caller.
func (m *maxReportedSizes) load(id uint64) reportedSize {
	sh := m.shard(id)
	sh.mu.RLock()
	r := sh.loadLocked(id)
	sh.mu.RUnlock()
	return r
}

// hasBucket reports whether any shard retains bucket bk.
func (m *maxReportedSizes) hasBucket(bk uint64) bool {
	for i := range m.shards {
		sh := &m.shards[i]
		sh.mu.RLock()
		_, ok := sh.buckets[bk]
		sh.mu.RUnlock()
		if ok {
			return true
		}
	}
	return false
}

// loadLocked returns id's recorded size fence; the caller holds sh.mu (read or write).
func (sh *maxSizeShard) loadLocked(id uint64) reportedSize {
	if b := sh.buckets[id>>sizeBucketBits]; b != nil {
		return b.entries[id]
	}
	return reportedSize{}
}

// storeLocked records a new size fence; the caller holds sh.mu for writing.
func (sh *maxSizeShard) storeLocked(clock *atomic.Uint64, id uint64, r reportedSize) {
	if sh.buckets == nil {
		sh.buckets = make(map[uint64]*sizeBucket)
	}
	bk := id >> sizeBucketBits
	b := sh.buckets[bk]
	if b == nil {
		b = &sizeBucket{entries: make(map[uint64]reportedSize)}
		sh.buckets[bk] = b
	}
	r.changed = clock.Add(1)
	b.entries[id] = r
	if len(b.entries) > b.peak {
		b.peak = len(b.entries)
	}
}

// forget removes a single removed file's size fence and shrinks sparse buckets.
func (m *maxReportedSizes) forget(id uint64) {
	sh := m.shard(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	bk := id >> sizeBucketBits
	b := sh.buckets[bk]
	if b == nil {
		return
	}
	delete(b.entries, id)
	sh.shrinkLocked(bk, b)
}

// retireRange drops every recorded size in [first, last], releasing whole
// aligned buckets in O(1) per shard so removed checkouts neither leak memory
// nor poison reused checkout slots.
func (m *maxReportedSizes) retireRange(first, last uint64) {
	if first > last {
		return
	}
	const mask = uint64(1)<<sizeBucketBits - 1
	firstB, lastB := first>>sizeBucketBits, last>>sizeBucketBits
	for i := range m.shards {
		sh := &m.shards[i]
		sh.mu.Lock()
		if len(sh.buckets) != 0 {
			for bk, b := range sh.buckets {
				if bk < firstB || bk > lastB {
					continue
				}
				bFirst := bk << sizeBucketBits
				bLast := bFirst | mask
				if first <= bFirst && bLast <= last {
					delete(sh.buckets, bk)
					continue
				}
				for id := range b.entries {
					if first <= id && id <= last {
						delete(b.entries, id)
					}
				}
				sh.shrinkLocked(bk, b)
			}
		}
		sh.mu.Unlock()
	}
}

// shrinkLocked drops an empty bucket or compacts one that shrank far below its
// peak, since Go maps do not release deleted bucket storage in place.
func (sh *maxSizeShard) shrinkLocked(bk uint64, b *sizeBucket) {
	if len(b.entries) == 0 {
		delete(sh.buckets, bk)
		return
	}
	if b.peak >= 1024 && len(b.entries) <= b.peak/4 {
		fresh := make(map[uint64]reportedSize, len(b.entries))
		maps.Copy(fresh, b.entries)
		b.entries = fresh
		b.peak = len(fresh)
	}
}

// clientReportedSizes lets only the connection that requested a truncate
// observe the smaller size on the same handle.
type clientReportedSizes struct {
	shards [sizeShards]clientSizeShard
}

type clientSizeShard struct {
	active  atomic.Int32 // len(byID) + len(pending), maintained under mu
	mu      sync.Mutex
	changed *sync.Cond
	byID    map[uint64]requestedSize
	pending map[uint64]bool
	_       [24]byte // pad to 64 bytes
}

func (cs *clientSizeShard) syncActiveLocked() {
	cs.active.Store(int32(len(cs.byID) + len(cs.pending)))
}

type requestedSize struct{ size, epoch uint64 }

type sizeCheck uint8

const (
	sizeCurrent sizeCheck = iota
	sizeRaced             // a newer observation or a resize overtook the stat
	sizeShrank            // a current sample is below the permitted size
)

// check both validates and records one sample. A stat collected before a
// completed truncate must not restore the old high-water mark; equally, an
// older GETATTR overtaken by a growing WRITE is not evidence of shrinkage.
func (s *clientReportedSizes) check(m *maxReportedSizes, id, size, sampled uint64) sizeCheck {
	idx := sizeShardIndex(id)
	cs := &s.shards[idx]
	ms := &m.shards[idx]

	// Lock-free client fast path: when this connection has no truncate
	// override or pending resize in this shard, validate and grow the shared
	// high-water mark directly without taking cs.mu. Re-checking cs.active
	// inside ms.mu pairs with begin()'s ms.mu fence so an in-flight fast-path
	// check cannot race past a pending resize.
	if cs.active.Load() == 0 {
		ms.mu.RLock()
		if cs.active.Load() == 0 {
			r := ms.loadLocked(id)
			if r.changed > sampled {
				ms.mu.RUnlock()
				return sizeRaced
			}
			if size == r.size {
				ms.mu.RUnlock()
				return sizeCurrent
			}
			ms.mu.RUnlock()

			if size > r.size {
				ms.mu.Lock()
				if cs.active.Load() == 0 {
					r = ms.loadLocked(id)
					if r.changed > sampled {
						ms.mu.Unlock()
						return sizeRaced
					}
					if size == r.size {
						ms.mu.Unlock()
						return sizeCurrent
					}
					if size > r.size {
						r.size = size
						ms.storeLocked(&m.clock, id, r)
						ms.mu.Unlock()
						return sizeCurrent
					}
				}
				ms.mu.Unlock()
			}
		} else {
			ms.mu.RUnlock()
		}
	}

	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.waitLocked(id)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	r := ms.loadLocked(id)
	floor := r.size
	if req, ok := cs.byID[id]; ok {
		if req.epoch == r.epoch {
			floor = req.size
		} else {
			delete(cs.byID, id)
			cs.syncActiveLocked()
		}
	}
	switch {
	case r.changed > sampled:
		return sizeRaced
	case size == floor:
		return sizeCurrent
	case size < floor:
		return sizeShrank
	case size < r.size:
		cs.byID[id] = requestedSize{size, r.epoch}
		cs.syncActiveLocked()
	default:
		r.size = size
		if _, had := cs.byID[id]; had {
			delete(cs.byID, id)
			cs.syncActiveLocked()
		}
	}
	ms.storeLocked(&m.clock, id, r)
	return sizeCurrent
}

func (cs *clientSizeShard) waitLocked(id uint64) {
	for cs.pending[id] {
		if cs.changed == nil {
			cs.changed = sync.NewCond(&cs.mu)
		}
		cs.changed.Wait()
	}
}

func (s *clientReportedSizes) begin(m *maxReportedSizes, id uint64) {
	cs := &s.shards[sizeShardIndex(id)]
	cs.mu.Lock()
	cs.waitLocked(id)
	if cs.pending == nil {
		cs.pending = make(map[uint64]bool)
	}
	cs.pending[id] = true
	cs.syncActiveLocked()
	// Fence against in-flight lock-free check() callers holding ms.mu so no
	// fast-path check can observe cs.active == 0 after begin() returns.
	ms := m.shard(id)
	ms.mu.Lock()
	ms.mu.Unlock()
	cs.mu.Unlock()
}

func (s *clientReportedSizes) finish(maximum *maxReportedSizes, id, size uint64, accepted bool) {
	idx := sizeShardIndex(id)
	cs := &s.shards[idx]
	ms := &maximum.shards[idx]
	cs.mu.Lock()
	if accepted {
		ms.mu.Lock()
		r := ms.loadLocked(id)
		if size < r.size {
			if cs.byID == nil {
				cs.byID = make(map[uint64]requestedSize)
			}
			cs.byID[id] = requestedSize{size, r.epoch}
		} else {
			r.size = size
			delete(cs.byID, id)
		}
		ms.storeLocked(&maximum.clock, id, r)
		ms.mu.Unlock()
	}
	delete(cs.pending, id)
	cs.syncActiveLocked()
	if cs.changed != nil {
		cs.changed.Broadcast()
	}
	cs.mu.Unlock()
}

func (s *clientReportedSizes) forget(id uint64) {
	cs := &s.shards[sizeShardIndex(id)]
	if cs.active.Load() == 0 {
		return
	}
	cs.mu.Lock()
	if _, ok := cs.byID[id]; ok {
		delete(cs.byID, id)
		cs.syncActiveLocked()
	}
	cs.mu.Unlock()
}

func (s *clientReportedSizes) retireRange(first, last uint64) {
	if first > last {
		return
	}
	for i := range s.shards {
		cs := &s.shards[i]
		if cs.active.Load() == 0 {
			continue
		}
		cs.mu.Lock()
		changed := false
		for id := range cs.byID {
			if first <= id && id <= last {
				delete(cs.byID, id)
				changed = true
			}
		}
		if changed {
			cs.syncActiveLocked()
		}
		cs.mu.Unlock()
	}
}

// beginSize holds back concurrent attributes until a client-requested resize
// reply has been sent. That client already updates its VM size safely as part
// of the resize operation.
func (e *encoder) beginSize(id, size uint64) {
	if e.sizes == nil {
		return
	}
	e.sizes.begin(e.maxSizes, id)
	e.sizeID, e.size, e.sizePending = id, size, true
}

func (e *encoder) acceptSize() { e.sizeAccepted = e.sizePending }

func (e *encoder) finishSize(sent bool) {
	if !e.sizePending {
		return
	}
	accepted := sent && e.sizeAccepted
	e.sizes.finish(e.maxSizes, e.sizeID, e.size, accepted)
	e.sizePending = false
}

// sampleSizes fences attributes collected from here on against later size changes.
func (e *encoder) sampleSizes() {
	if e.maxSizes != nil {
		e.sampled = e.maxSizes.clock.Load()
	}
}

func (e *encoder) checkSize(a *attrs) sizeCheck {
	if a.typ != typeReg || e.sizes == nil || e.sizePending && e.sizeID == a.fileid {
		return sizeCurrent
	}
	return e.sizes.check(e.maxSizes, a.fileid, a.size, e.sampled)
}

// admitSize3 retries a raced sample. Only an unexpected shrink in the same
// live generation retires it; two concurrent page-ins must not retire the
// new handle issued after the first one.
func (s *Server) admitSize3(e *encoder, a *attrs, gen uint64) (retry bool, st status) {
	switch e.checkSize(a) {
	case sizeCurrent:
		return false, stOK
	case sizeRaced:
		return true, stOK
	}
	id, m := a.fileid, e.maxSizes
	sh := m.shard(id)
	sh.retire.Lock()
	defer sh.retire.Unlock()
	if s.FS.Generation(id) != gen {
		return false, stStale
	}
	// Another observer may have published a change since checkSize.
	sh.mu.RLock()
	changed := sh.loadLocked(id).changed
	sh.mu.RUnlock()
	if changed > e.sampled {
		return true, stOK
	}
	s.Recall(id)
	if s.FS.RetireHandle(id) {
		sh.mu.Lock()
		sh.storeLocked(&m.clock, id, reportedSize{epoch: sh.loadLocked(id).epoch + 1})
		sh.mu.Unlock()
	}
	return false, stStale
}

// fattr3 encodes attributes; callers admit the size before publishing the reply.
func fattr3(e *encoder, a *attrs) {
	e.u32(uint32(a.typ))
	e.u32(a.mode)
	e.u32(a.nlink)
	e.u32(a.uid)
	e.u32(a.gid)
	e.u64(a.size)
	e.u64(a.size) // used
	e.u32(a.major)
	e.u32(a.minor)
	e.u64(0) // fsid: the one export
	e.u64(a.fileid)
	time3(e, a.mtime) // atime
	time3(e, a.mtime)
	time3(e, a.mtime) // ctime
}

// time3 appends t as an nfstime3.
func time3(e *encoder, t time.Time) {
	e.u32(uint32(t.Unix()))
	e.u32(uint32(t.Nanosecond()))
}

// postAttrs3 omits optional attributes rather than advertising bytes past EOF.
func postAttrs3(e *encoder, a *attrs) {
	ok := e.checkSize(a) == sizeCurrent
	e.bool(ok)
	if ok {
		fattr3(e, a)
	}
}

// postOp3 appends the post_op_attr of file id at p, absent when p cannot
// be stat'ed.
func (s *Server) postOp3(e *encoder, id uint64, p string) {
	a, err := s.stat(id, p)
	if err != nil {
		e.bool(false)
		return
	}
	postAttrs3(e, &a)
}

// wcc3 appends wcc_data: the wcc_attr of pre (nil: absent), then the
// current attributes of file id at p.
func (s *Server) wcc3(e *encoder, pre *attrs, id uint64, p string) {
	preAttrs3(e, pre)
	s.postOp3(e, id, p)
}

// preAttrs3 encodes the pre-change size and timestamps shared by WCC replies.
func preAttrs3(e *encoder, pre *attrs) {
	if pre == nil {
		e.bool(false)
	} else {
		e.bool(true)
		e.u64(pre.size)
		time3(e, pre.mtime)
		time3(e, pre.mtime) // ctime
	}
}

// sattr3 is a decoded sattr3: the attributes a client sets.
type sattr3 struct {
	mode, uid, gid                                       uint32
	size                                                 uint64
	atime, mtime                                         time.Time
	setMode, setUID, setGID, setSize, setAtime, setMtime bool
}

// decodeSattr3 reads an sattr3.
func decodeSattr3(d *decoder) (a sattr3) {
	if a.setMode = d.bool(); a.setMode {
		a.mode = d.u32()
	}
	if a.setUID = d.bool(); a.setUID {
		a.uid = d.u32()
	}
	if a.setGID = d.bool(); a.setGID {
		a.gid = d.u32()
	}
	if a.setSize = d.bool(); a.setSize {
		a.size = d.u64()
	}
	a.atime, a.setAtime = decodeSetTime3(d)
	a.mtime, a.setMtime = decodeSetTime3(d)
	return a
}

// decodeSetTime3 reads a set_atime or set_mtime: false for DONT_CHANGE.
func decodeSetTime3(d *decoder) (time.Time, bool) {
	switch d.u32() {
	case 0: // DONT_CHANGE
		return time.Time{}, false
	case 1: // SET_TO_SERVER_TIME
		return time.Now(), true
	case 2: // SET_TO_CLIENT_TIME
		sec := d.u32()
		nsec := d.u32()
		return time.Unix(int64(sec), int64(nsec)), true
	}
	d.fail()
	return time.Time{}, false
}

// apply3 sets a on the entry at p, which a creating procedure just made.
func (s *Server) apply3(p string, a *sattr3) status {
	info, err := s.FS.Lstat(p)
	if err != nil {
		return statusOf(err)
	}
	return s.applyTo3(s.FS.IDOf(p, info), p, info, a)
}

// applyTo3 sets a on file id, at p, which info describes, as SETATTR and the
// creating procedures do. The mode of a symlink is left alone: its permission bits
// mean nothing, and billy's Chmod follows the link, changing the target or
// failing ENOENT for a dangling one. Ownership changes the link itself
// (Lchown); a size is refused on a symlink.
//
// The size goes first, so a truncate still works when the same call removes
// write permission, and the mode after the owner, which a chown may strip
// of setuid and setgid.
func (s *Server) applyTo3(id uint64, p string, info os.FileInfo, a *sattr3) status {
	link := info.Mode()&os.ModeSymlink != 0
	if a.setSize {
		if link {
			return stNotSupp
		}
		if st := s.truncate3(id, p, a.size); st != stOK {
			return st
		}
	}
	if a.setUID || a.setGID {
		cur, _ := unixstat.Of(info)
		uid, gid := cur.UID, cur.GID
		if a.setUID {
			uid = a.uid
		}
		if a.setGID {
			gid = a.gid
		}
		if uid != cur.UID || gid != cur.GID {
			if err := s.FS.Lchown(p, int(uid), int(gid)); err != nil {
				return statusOf(err)
			}
		}
	}
	if a.setMode && !link && a.mode&0o7777 != posixMode(info.Mode()) {
		if info.Mode().IsRegular() && info.Mode()&0o200 != 0 && a.mode&0o200 == 0 {
			s.keepWritable3(id, p)
		}
		if err := s.FS.Chmod(p, goMode(a.mode)); err != nil {
			return statusOf(err)
		}
	}
	if a.setAtime || a.setMtime {
		atime, mtime := info.ModTime(), info.ModTime()
		if a.setAtime {
			atime = a.atime
		}
		if a.setMtime {
			mtime = a.mtime
		}
		if err := s.FS.Chtimes(p, atime, mtime); err != nil {
			return statusOf(err)
		}
	}
	return stOK
}

// keepWritable3 keeps file id, at p, open for writing before it loses its
// owner's write permission, for writes the client still sends (v3State.kept).
func (s *Server) keepWritable3(id uint64, p string) {
	if s.v3.kept.Has(keptKey{id: id}) {
		return
	}
	if f, _, err := s.openID(id, p, os.O_WRONLY); err == nil {
		s.v3.kept.Keep(keptKey{id: id}, f)
	}
}

// truncate3 sets the size of file id, at p, through its kept file when the
// backend refuses to open it for writing (v3State.kept). Size 0 opens with
// O_TRUNC, so a file from a lower layer is not copied up only to be emptied;
// that open truncates before it can tell whether a rename put another file
// at p, so the caller has just checked that p holds id.
func (s *Server) truncate3(id uint64, p string, size uint64) status {
	if size > math.MaxInt64 {
		return stInval
	}
	flag := os.O_WRONLY
	if size == 0 {
		flag |= os.O_TRUNC
	}
	f, _, err := s.openID(id, p, flag)
	if errors.Is(err, os.ErrPermission) {
		if ok, kerr := s.v3.kept.With(keptKey{id: id}, func(f billy.File) error { return f.Truncate(int64(size)) }); ok {
			return statusOf(kerr)
		}
	}
	if err != nil {
		return statusOf(err)
	}
	if size != 0 {
		err = f.Truncate(int64(size))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return statusOf(err)
}
