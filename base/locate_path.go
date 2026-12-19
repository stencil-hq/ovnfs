package base

import (
	"os"
	"strings"
	"sync/atomic"
)

// The first entry in a directory owns its complete path. Siblings borrow
// that prefix and keep just a basename until a handle needs the full path.
// A shared name never carries a decision about visibility.
type compactPath struct {
	dir    *string // nil when tail is already the full path
	tail   string
	joined atomic.Pointer[string]
}

func rememberPath(dir, name string) *compactPath {
	if dir == "" {
		return &compactPath{tail: strings.Clone(name)}
	}
	return &compactPath{tail: dir + "/" + name}
}

// A listing supplies the directory separately; don't join it just to split it.
func viewName(view string, info os.FileInfo, listed bool) (dir, name string) {
	if listed {
		return view, info.Name()
	}
	return splitView(view)
}

// splitView splits a relative view path the same way a listing supplies it.
func splitView(p string) (dir, name string) {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i], p[i+1:]
	}
	return "", p
}

func (p *compactPath) parts() (dir, name string) {
	if p.dir == nil {
		return splitView(p.tail)
	}
	return *p.dir, p.tail
}

func (p *compactPath) matches(dir, name string) bool {
	d, n := p.parts()
	return n == name && d == dir
}

func (p *compactPath) full() string {
	if q := p.joined.Load(); q != nil {
		return *q
	}
	return p.materialize()
}

func (p *compactPath) materialize() string {
	if p.dir == nil {
		return p.tail
	}
	// Concurrent first resolutions can only construct the same spelling.
	q := *p.dir + "/" + p.tail
	p.joined.Store(&q)
	return q
}
