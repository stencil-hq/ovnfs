package base

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/ident"
)

// Even identical metadata for the head name does not make the older
// names of a different snapshot valid in this one.
func TestFencedMemoSameVersionDifferentNames(t *testing.T) {
	var a, b Caches
	id, _ := ident.New(ident.State, 42)
	info := capturedInfo{size: 9}
	a.observe(id, "deps", "private", info)
	a.observe(id, "deps", "common", info)
	b.observe(id, "deps", "common", info)
	private := func(p string) bool { return p == "deps/private" }
	if p, _, ok := b.seen.get(id, private); ok {
		t.Errorf("other snapshot's alias visible at %q", p)
	}
	if _, got, ok := a.seen.get(id, private); !ok || got.Size() != 9 {
		t.Error("original snapshot lost its alias")
	}
	if p, got, ok := b.seen.get(id, nil); !ok || p != "deps/common" || got.Name() != "common" {
		t.Errorf("new snapshot lost its own name: %q, %v", p, ok)
	}
}

// A dependency's inode can be unchanged across captures even when its size
// or aliases changed. Never merge a snapshot's observations with another's.
func TestFencedMemoVersionsAndAliases(t *testing.T) {
	host := filepath.Join(t.TempDir(), "item")
	observe := func(c *Caches, name, data string) {
		t.Helper()
		if err := os.WriteFile(host, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(host)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := ident.New(ident.State, 42)
		c.observe(id, "pkg", name, info)
	}
	var before, after Caches
	observe(&before, "index", "old")
	observe(&after, "index", "rewritten")
	observe(&after, "alias", "rewritten")
	id, _ := ident.New(ident.State, 42)
	for _, tc := range []struct {
		c    *Caches
		name string
		size int64
	}{{&before, "pkg/index", 3}, {&before, "pkg/alias", -1}, {&after, "pkg/index", 9}, {&after, "pkg/alias", 9}} {
		p, info, ok := tc.c.seen.get(id, func(p string) bool { return p == tc.name })
		if ok != (tc.size >= 0) || ok && (p != tc.name || info.Size() != tc.size) {
			t.Errorf("wanted %s size %d, got %q %v (found %t)", tc.name, tc.size, p, info, ok)
		}
	}
}
