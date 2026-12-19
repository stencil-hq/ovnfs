//go:build linux || windows

package base

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/ident"
)

// A listing can race a lookup of any alias. Locate checks visibility by
// looking up the same inode again, and must be able to skip a hidden name.
func TestMemoConcurrentAliases(t *testing.T) {
	var c Caches
	m := &c.locator.memo
	const ino = 37
	id, _ := ident.New(ident.State, ino)
	m.put(1, "out", "first")
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			name := fmt.Sprintf("lib-%d", i%6)
			want := "out/" + name
			for range 16 {
				c.observe(id, "out", name, capturedInfo{size: 42})
				if _, info, ok := c.seen.get(id, func(p string) bool { return p == want }); !ok || info.Name() != name || info.Size() != 42 {
					t.Errorf("missing pre-fence metadata for %s", want)
				}
				p, ok := m.find(ino, func(p string) bool {
					m.put(ino, "out", name)
					return p == want
				})
				if !ok || p != want {
					t.Errorf("lost alias %s: %q, %v", want, p, ok)
				}
			}
		})
	}
	wg.Wait()
	m.put(ino, "", ".env")
	m.put(ino, "out", "lib-1")
	if p, ok := m.find(ino, func(string) bool { return true }); !ok || p != ".env" {
		t.Fatalf("newest distinct name = %q, %v", p, ok)
	}
}

// Both the sharing index and the pre-fence table may evict entries,
// but neither can invalidate a previously issued handle (#115).
func TestMemoSurvivesEviction(t *testing.T) {
	var c Caches
	const files = 1<<16 + 1
	dir := func(i int) string { return "node_modules/pkg-" + strconv.Itoa(i/4) + "/dist" }
	for i := range files {
		id, _ := ident.New(ident.State, uint64(i))
		c.observe(id, dir(i), strconv.Itoa(i%4), capturedInfo{size: int64(i)})
	}
	runtime.GC()
	for i := range files {
		p, ok := c.locate(nil, uint64(i), func(string) bool { return true })
		if !ok || p != dir(i)+"/"+strconv.Itoa(i%4) {
			t.Fatalf("inode %d locates at %q, %v", i, p, ok)
		}
	}
}

func TestMemoRechecksLatestName(t *testing.T) {
	var m memo
	m.put(2, "cache", "first")
	m.put(1, "cache", "old")
	check := func(want string, shown func(string) bool) {
		t.Helper()
		if p, ok := m.find(1, shown); !ok || p != want {
			t.Fatalf("found %q, %v; want %q", p, ok, want)
		}
	}
	anyName := func(string) bool { return true }
	check("cache/old", anyName)
	if p, ok := m.find(1, func(string) bool { return false }); ok || p != "" {
		t.Fatalf("hidden name resolves to %q, %v", p, ok)
	}
	m.put(1, "cache", "new")
	check("cache/new", anyName)
	check("cache/old", func(p string) bool { return p != "cache/new" })
}

func TestMemoNamedCollision(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows stat reports no link count")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "new")
	writeTestFile(t, path, "x")
	if err := os.Link(path, filepath.Join(dir, "alias")); err != nil {
		t.Skipf("cannot create a hard link: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Model an existing holder of the hash. The colliding path must
	// fall back to its inode without replacing the original name.
	const collision = "deps/new"
	id := ident.Named(pathHash(collision))
	var c Caches
	c.names = map[ident.ID]string{id: "deps/old"}
	state, ok := ident.Of(c.listedInfo(info, "", "deps", true))
	if !ok || state.Space() != ident.State {
		t.Fatalf("colliding identity = %v, %v", state, ok)
	}
	if p, ok := c.locate(nil, state.Value(), func(string) bool { return true }); !ok || p != collision {
		t.Fatalf("state fallback resolves to %q, %v", p, ok)
	}
	if p, ok := c.named(id); !ok || p != "deps/old" {
		t.Fatalf("original identity resolves to %q, %v", p, ok)
	}
}

func TestMemoSnapshotIsolation(t *testing.T) {
	var a, b Caches
	id, _ := ident.New(ident.State, 42)
	a.observe(id, "cache", "file", capturedInfo{size: 1})
	b.observe(id, "cache", "file", capturedInfo{size: 2})
	a.observe(id, "cache", "file", capturedInfo{size: 3})
	a.observe(id, "other", "file", capturedInfo{size: 4})
	for i, c := range []*Caches{&a, &b} {
		p, info, ok := c.seen.get(id, func(p string) bool { return p == "cache/file" })
		if !ok || p != "cache/file" || info.Name() != "file" || info.Size() != int64(i+1) {
			t.Fatalf("snapshot %d: %q, %v, %v", i, p, info, ok)
		}
	}
	if _, _, ok := b.seen.get(id, func(p string) bool { return p == "other/file" }); ok {
		t.Fatal("an alias from another snapshot was visible")
	}
}
