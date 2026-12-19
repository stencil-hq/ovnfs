//go:build linux || windows

package base

import "sync"

// memo remembers the view paths of the State identities a snapshot handed
// out, by inode, for the snapshot's life: at most every entry it shows, with
// each name. A frontend names an entry by its id alone for as long as its
// kernel holds it, and an id a snapshot forgot is stale for good where the
// kernel resolves only that id, as in a lookup relative to an open directory
// (#115).
type memo struct {
	mu    sync.RWMutex
	names map[uint64]*located
	count int64 // paths, including aliases of an already known inode
}

// located is one observed name of an inode, with the names observed before
// it. Different names of one inode are hard links. Never changed once
// remembered, so a chain is walked without the lock.
type located struct {
	path string
	next *located
}

// has reports whether the chain from e holds name p.
func (e *located) has(p string) bool {
	for ; e != nil; e = e.next {
		if e.path == p {
			return true
		}
	}
	return false
}

// put remembers that the entry with inode ino is at view path p.
func (m *memo) put(ino uint64, p string) {
	m.mu.RLock()
	head := m.names[ino]
	m.mu.RUnlock()
	if head.has(p) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	head = m.names[ino]
	if head.has(p) {
		return
	}
	if m.names == nil {
		m.names = make(map[uint64]*located)
	}
	m.count++
	m.names[ino] = &located{path: p, next: head}
}

func (l *locator) entries() int64 {
	l.memo.mu.RLock()
	defer l.memo.mu.RUnlock()
	return l.memo.count
}

// find tries each remembered name of ino until shown accepts one.
func (m *memo) find(ino uint64, shown func(string) bool) (string, bool) {
	m.mu.RLock()
	e := m.names[ino]
	m.mu.RUnlock()
	for ; e != nil; e = e.next {
		if shown(e.path) {
			return e.path, true
		}
	}
	return "", false
}
