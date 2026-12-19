package base

import (
	"os"
	"sync/atomic"
	"time"
	"weak"

	"github.com/stencil-hq/ovnfs/internal/ident"
	"github.com/stencil-hq/ovnfs/internal/unixstat"
)

// seenBits sizes the per-snapshot table of pre-fence cache-root entries
// handed to clients (1<<seenBits slots): 256 KiB of slot pointers once used.
const seenBits = 15

// fencedMemo remembers the pre-fence path and metadata of non-directory cache
// entries a snapshot handed out, keyed by their hosted identity (a State
// inode or a Named file). Reads are lock-free. A newer identity in
// the same slot replaces an older one, and multiple names of one identity
// chain in the slot.
//
// When the folder later changes or removes a cache entry, the fence hides it
// from lookups and listings so builds never consume newer host output (#58),
// while frontends that still hold its handle can read its pre-fence metadata
// or replace it cleanly on a truncating write instead of failing ESTALE.
type fencedMemo struct {
	table atomic.Pointer[seenTable]
}

// A single weak reference per table lets other snapshots find identical
// observations without retaining the snapshot or registering a weak pointer
// for every filename. Only the snapshot's own slots determine visibility.
type seenTable struct {
	slots *[1 << seenBits]atomic.Pointer[seenEntry]
	ref   *weak.Pointer[seenTable] // separately allocated: a pointer into t would keep t alive
}

// The ID is only a negative filter: avoid chasing a weak pointer and
// reading another table on collisions. Concurrent publishers can leave
// mismatched hints; always check the entry from the table itself.
var recentObservations [1 << seenBits]struct {
	id    atomic.Uint64
	table atomic.Pointer[weak.Pointer[seenTable]]
}

func seenIndex(id ident.ID) uint64 {
	return (uint64(id) * 0x9e3779b97f4a7c15) >> (64 - seenBits)
}

// Keep nearby inode hints together during a directory walk. The
// authoritative per-snapshot table still uses its original slot hash.
func hintIndex(id ident.ID) uint64 { return uint64(id) % uint64(len(recentObservations)) }

func priorObservation(id ident.ID, dir, name string) *seenEntry {
	hint := &recentObservations[hintIndex(id)]
	if hint.id.Load() != uint64(id) {
		return nil
	}
	// The nonzero ID is published after the table reference.
	t := hint.table.Load().Value()
	if t == nil {
		return nil
	}
	e := t.slots[seenIndex(id)].Load()
	if e == nil || e.info.id != id || !e.info.path.matches(dir, name) {
		return nil
	}
	return e
}

// seenEntry is one observed non-directory entry below a cache root.
type seenEntry struct {
	next *seenEntry
	info fencedInfo
}

// fencedInfo is a self-contained snapshot of a fenced file's pre-fence
// metadata, carrying its identity and POSIX stat fields.
type fencedInfo struct {
	path  *compactPath
	mtime time.Time
	size  int64
	mode  os.FileMode
	stat  unixstat.Info
	id    ident.ID
}

func (i *fencedInfo) Name() string {
	_, name := i.path.parts()
	return name
}

func (i *fencedInfo) Size() int64        { return i.size }
func (i *fencedInfo) Mode() os.FileMode  { return i.mode }
func (i *fencedInfo) ModTime() time.Time { return i.mtime }
func (i *fencedInfo) IsDir() bool        { return false }
func (i *fencedInfo) Sys() any           { return i.stat }
func (i *fencedInfo) Identity() ident.ID { return i.id }

// snapshotFenced extracts a self-contained pre-fence FileInfo for entry p.
func snapshotFenced(id ident.ID, p *compactPath, info os.FileInfo) fencedInfo {
	st, ok := unixstat.Of(info)
	if !ok {
		st = unixstat.Info{Nlink: 1}
	} else if st.Nlink == 0 {
		st.Nlink = 1
	}
	return fencedInfo{
		path:  p,
		size:  info.Size(),
		mode:  info.Mode(),
		mtime: info.ModTime(),
		stat:  st,
		id:    id,
	}
}

func (m *fencedMemo) ensureTable() *seenTable {
	if t := m.table.Load(); t != nil {
		return t
	}
	t := &seenTable{slots: new([1 << seenBits]atomic.Pointer[seenEntry])}
	ref := weak.Make(t)
	t.ref = &ref
	m.table.CompareAndSwap(nil, t)
	return m.table.Load()
}

// Publish the name in this snapshot's locator before a fence hit can
// bypass it. A prior snapshot may contribute storage, never visibility.
func (c *Caches) recordPath(id ident.ID, dir, name string, prior *seenEntry) *compactPath {
	var p *compactPath
	if prior != nil {
		p = prior.info.path
	}
	if id.IsNamed() {
		if p == nil {
			// name already checked for a collision and holds the full path.
			q, _ := c.named(id)
			p = &compactPath{tail: q}
		}
		return p
	}
	p = c.locator.record(id.Value(), dir, name, p)
	if p == nil {
		p = rememberPath(dir, name)
	}
	return p
}

// observe remembers the pre-fence metadata of a non-directory cache entry.
func (c *Caches) observe(id ident.ID, dir, name string, info os.FileInfo) {
	if !id.Hosted() || info.IsDir() {
		return
	}
	t := c.seen.ensureTable()
	i := seenIndex(id)
	slot := &t.slots[i]
	var prior *seenEntry
	var snap fencedInfo
	for {
		old := slot.Load()
		var next *seenEntry
		if old != nil && old.info.id == id {
			for e := old; e != nil; e = e.next {
				if e.info.path.matches(dir, name) {
					return
				}
			}
			next = old
		}
		if snap.id == 0 {
			prior = priorObservation(id, dir, name)
			snap = snapshotFenced(id, c.recordPath(id, dir, name, prior), info)
		}
		// Never import an alias chain or a different version of the file.
		entry := prior
		if entry == nil || entry.next != next || entry.info != snap {
			entry = &seenEntry{info: snap, next: next}
		}
		if slot.CompareAndSwap(old, entry) {
			hint := &recentObservations[hintIndex(id)]
			hint.table.Store(t.ref)
			hint.id.Store(uint64(id))
			return
		}
	}
}

// get returns the first remembered name and pre-fence metadata of id accepted
// by match (or the head entry when match is nil).
func (m *fencedMemo) get(id ident.ID, match func(p string) bool) (string, os.FileInfo, bool) {
	if !id.Hosted() {
		return "", nil, false
	}
	t := m.table.Load()
	if t == nil {
		return "", nil, false
	}
	for e := t.slots[seenIndex(id)].Load(); e != nil && e.info.id == id; e = e.next {
		if p := e.info.path.full(); match == nil || match(p) {
			return p, &e.info, true
		}
	}
	return "", nil, false
}
