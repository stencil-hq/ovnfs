package checkout

import (
	"path/filepath"
	"reflect"
	"strings"

	"github.com/stencil-hq/ovnfs/rules"
)

// cacheWatchDepth is how many levels below a cache root the folder watcher
// follows: none, so a cache root costs one watch however many directories
// node_modules holds. Nothing relies on its events (see useCaches).
const cacheWatchDepth = 0

// watchSkip reports whether the folder watcher leaves directory p unwatched:
// it lies below a hidden root, which nothing reads, or deeper than
// cacheWatchDepth below a cache root. A change there is not reported, so a
// cache snapshot is never taken to be current on the watcher's word (see
// useCaches). Every base on the folder must agree, since their roots differ
// by revision, and the innermost watched folder p lies in decides, since a
// source folder can sit inside another's cache root (an agent's worktree);
// a directory holding a watched folder is never skipped. A folder with no
// base yet, watched while its first capture runs, skips what lies below a
// node_modules directory, which the built-in rules always make a cache root;
// the watcher applies the base's own roots once it exists (see setSkips).
func (r *Registry) watchSkip(p string) bool {
	r.skipMu.Lock()
	defer r.skipMu.Unlock()
	var inner string
	for dir := range r.skips {
		rel, ok := below(dir, p)
		if !ok {
			if _, holds := below(p, dir); holds {
				return false
			}
			continue
		}
		if rel == "" {
			return false
		}
		if len(dir) > len(inner) {
			inner = dir
		}
	}
	if inner == "" {
		return false
	}
	rel, _ := below(inner, p)
	bases := r.skips[inner]
	if len(bases) == 0 {
		return belowNodeModules(rel)
	}
	for _, roots := range bases {
		if !skipsBelow(roots, rel) {
			return false
		}
	}
	return true
}

// belowNodeModules reports whether the slash path rel lies strictly below a
// directory named node_modules.
func belowNodeModules(rel string) bool {
	for {
		dir, rest, more := strings.Cut(rel, "/")
		if !more {
			return false
		}
		if dir == "node_modules" {
			return true
		}
		rel = rest
	}
}

// skipsBelow reports whether rel lies where a base with roots is not watched.
func skipsBelow(roots map[string]rules.Class, rel string) bool {
	for at := 0; at < len(rel); {
		next := strings.IndexByte(rel[at:], '/')
		end := len(rel)
		if next >= 0 {
			end = at + next
		}
		switch roots[rel[:end]] {
		case rules.Hidden:
			return true
		case rules.Cache:
			return strings.Count(rel[end:], "/") > cacheWatchDepth
		}
		if next < 0 {
			break
		}
		at = end + 1
	}
	return false
}

// setSkips records, for watchSkip, every folder in want by its real path with
// the roots of the bases on it (none for a folder whose captures are reused
// but which no base is on yet), and reports whether that changed; r.mu is
// held for reading and r.watchMu held.
func (r *Registry) setSkips(want map[string]bool) bool {
	skips := make(map[string][]map[string]rules.Class, len(want))
	for dir := range want {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			if _, ok := skips[real]; !ok {
				skips[real] = nil
			}
		}
	}
	for _, b := range r.bases {
		if m := b.view.Meta(); m.Remote == nil && m.Dir != "" && want[m.Dir] {
			if real, err := filepath.EvalSymlinks(m.Dir); err == nil {
				skips[real] = append(skips[real], b.view.Roots())
			}
		}
	}
	r.skipMu.Lock()
	changed := !reflect.DeepEqual(r.skips, skips)
	r.skips = skips
	r.skipMu.Unlock()
	return changed
}

// skipFolder makes watchSkip treat dir as a watched folder before the watcher
// first walks it, keeping what it knows of the folder's bases; r.watchMu is
// held.
func (r *Registry) skipFolder(dir string) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return
	}
	r.skipMu.Lock()
	defer r.skipMu.Unlock()
	if _, ok := r.skips[real]; !ok {
		if r.skips == nil {
			r.skips = make(map[string][]map[string]rules.Class)
		}
		r.skips[real] = nil
	}
}
