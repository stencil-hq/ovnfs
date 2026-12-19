//go:build linux || windows

package base

import (
	"hash/maphash"
	"strings"
	"sync"
)

// memo remembers the view paths of the State identities a snapshot handed
// out, by inode, for the snapshot's life: at most every entry it shows, with
// each name. A frontend names an entry by its id alone for as long as its
// kernel holds it, and an id a snapshot forgot is stale for good where the
// kernel resolves only that id, as in a lookup relative to an open directory
// (#115).
type memo struct {
	mu        sync.RWMutex
	names     map[uint64]*compactPath // newest name, usually the only one
	older     map[uint64][]*compactPath
	spellings *spellings
}

// These hints only point at strings retained by the locator. Bound their
// cost even when every directory and every basename is different.
type spellings struct {
	dirs  [512]directoryHint
	names [256]string
	last  *directoryHint
}

type directoryHint struct {
	hash   uint64
	dir    string
	shared *string // created on the first sibling, independent of slot reuse
}

func (l *locator) record(ino uint64, dir, name string, p *compactPath) *compactPath {
	return l.memo.record(ino, dir, name, p)
}

// known returns the matching name, if any. The caller holds mu.
func (m *memo) known(ino uint64, dir, name string) *compactPath {
	if p := m.names[ino]; p != nil && p.matches(dir, name) {
		return p
	}
	for _, p := range m.older[ino] {
		if p.matches(dir, name) {
			return p
		}
	}
	return nil
}

var spellingSeed = maphash.MakeSeed()

// Remember one full path while a directory has no siblings. Only the
// second file needs a separate prefix, backed by the first path's bytes.
// Replacing a hint never mutates a prefix already handed to a compactPath.
func (s *spellings) remember(dir, name string) *compactPath {
	if dir == "" {
		return rememberPath(dir, name)
	}
	d := s.last
	if d == nil || d.dir != dir {
		h := maphash.String(spellingSeed, dir)
		d = &s.dirs[h%uint64(len(s.dirs))]
		if d.hash != h && d.dir != "" {
			d = &s.dirs[(h>>32)%uint64(len(s.dirs))]
		}
		s.last = d
		if d.hash != h || d.dir != dir {
			p := rememberPath(dir, name)
			*d = directoryHint{hash: h, dir: p.tail[:len(dir)]}
			return p
		}
	}
	if d.shared == nil {
		d.shared = new(d.dir)
	}
	n := &s.names[maphash.String(spellingSeed, name)%uint64(len(s.names))]
	if *n != name {
		*n = strings.Clone(name)
	}
	return &compactPath{dir: d.shared, tail: *n}
}

func (m *memo) put(ino uint64, dir, name string) {
	m.mu.RLock()
	known := m.known(ino, dir, name)
	m.mu.RUnlock()
	if known == nil {
		m.record(ino, dir, name, nil)
	}
}

// record installs a path before its pre-fence metadata becomes visible.
// A metadata eviction never removes a name or adds it a second time.
func (m *memo) record(ino uint64, dir, name string, p *compactPath) *compactPath {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.names[ino]; ok {
		if known := m.known(ino, dir, name); known != nil {
			return known
		}
		if m.older == nil {
			m.older = make(map[uint64][]*compactPath)
		}
		m.older[ino] = append(m.older[ino], old)
	} else if m.names == nil {
		m.names = make(map[uint64]*compactPath)
	}
	if p == nil {
		if m.spellings == nil {
			m.spellings = new(spellings)
		}
		p = m.spellings.remember(dir, name)
	}
	m.names[ino] = p
	return p
}

// find tries each name, newest first. shown may record more names, so drop
// the lock first. Appending aliases never changes an existing slice element.
func (m *memo) find(ino uint64, shown func(string) bool) (string, bool) {
	m.mu.RLock()
	head := m.names[ino]
	var older []*compactPath
	if m.older != nil {
		older = m.older[ino]
	}
	m.mu.RUnlock()
	if head == nil {
		return "", false
	}
	if p := head.full(); shown(p) {
		return p, true
	}
	for i := len(older) - 1; i >= 0; i-- {
		if p := older[i].full(); shown(p) {
			return p, true
		}
	}
	return "", false
}
