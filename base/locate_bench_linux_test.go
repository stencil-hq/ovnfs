//go:build linux

package base

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"syscall"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/internal/ident"
)

type benchPathInfo struct {
	st        syscall.Stat_t
	dir, name string
}

func (i *benchPathInfo) Name() string       { return i.name }
func (i *benchPathInfo) Mode() os.FileMode  { return 0o644 }
func (i *benchPathInfo) Size() int64        { return 128 }
func (i *benchPathInfo) Sys() any           { return &i.st }
func (i *benchPathInfo) ModTime() time.Time { return time.Unix(12345, 0) }
func (i *benchPathInfo) IsDir() bool        { return false }

func pathFixtures(n int, varied bool) []benchPathInfo {
	entries := make([]benchPathInfo, n)
	for i := range entries {
		k := i % 32
		if varied {
			k = i
		}
		entries[i] = benchPathInfo{
			st:   syscall.Stat_t{Ino: uint64(i + 1), Nlink: 1},
			dir:  fmt.Sprintf("projects/monorepo/clients/editor/node_modules/.pnpm/@vendor+package-%06d@1.2.3_react@19.0.0/node_modules/@vendor/package-%06d/dist/esm/components", i/32, i/32),
			name: fmt.Sprintf("component-%06d.d.ts", k),
		}
	}
	return entries
}

func listedBench(c *Caches, info *benchPathInfo) {
	c.listedInfo(info, "", info.dir, true)
}

func pathMemory() int64 {
	runtime.GC()
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	return int64(s[0].Value.Uint64())
}

// One iteration indexes complete listings. Use -benchtime=1x to measure
// the cold build. Also report live heap after resolving every handle once.
// Fixture creation, handle resolution and GC are outside the timed interval.
func BenchmarkCompactRetain(b *testing.B) {
	const files = 12288
	for _, v := range []struct {
		name                   string
		snapshots              int
		varied, disjoint, wide bool
	}{
		{name: "shared/repeated", snapshots: 6},
		{name: "shared/unique", snapshots: 6, varied: true},
		{name: "single/repeated", snapshots: 1},
		{name: "single/unique", snapshots: 1, varied: true},
		{name: "disjoint/repeated", snapshots: 6, disjoint: true},
		{name: "disjoint/unique", snapshots: 6, varied: true, disjoint: true},
		{name: "one-file-per-dir", snapshots: 1, varied: true, wide: true},
	} {
		b.Run(v.name, func(b *testing.B) {
			total := files
			if v.disjoint {
				total *= v.snapshots
			}
			entries := pathFixtures(total, v.varied)
			if v.wide {
				for i := range entries {
					entries[i].dir += fmt.Sprintf("/widget-%d", i)
				}
			}
			start := pathMemory()
			b.ResetTimer()
			var caches []Caches
			for range b.N {
				caches = make([]Caches, v.snapshots)
				for j := range caches {
					start := (j * files) % len(entries)
					for i := start; i < start+files; i++ {
						listedBench(&caches[j], &entries[i])
					}
				}
			}
			b.StopTimer()
			n := float64(v.snapshots * files)
			b.ReportMetric(float64(pathMemory()-start)/n, "heap-B/path")
			first := time.Now()
			for j := range caches {
				offset := (j * files) % len(entries)
				for i := offset; i < offset+files; i++ {
					e := &entries[i]
					p, ok := caches[j].locate(nil, e.st.Ino, func(string) bool { return true })
					if !ok || p == "" {
						b.Fatalf("cannot resolve inode %d", e.st.Ino)
					}
				}
			}
			b.ReportMetric(float64(time.Since(first).Nanoseconds())/n, "first-ns/path")
			b.ReportMetric(float64(pathMemory()-start)/n, "resolved-B/path")
			runtime.KeepAlive(entries)
			runtime.KeepAlive(caches)
		})
	}
}

func BenchmarkCompactRelist(b *testing.B) {
	entries := pathFixtures(1024, false)
	var c Caches
	for i := range entries {
		listedBench(&c, &entries[i])
	}
	b.ResetTimer()
	for i := range b.N {
		listedBench(&c, &entries[i%len(entries)])
	}
}

// Warm the complete working set before measuring repeated resolutions.
func BenchmarkCompactLocate(b *testing.B) {
	for _, n := range []int{1, 1024, 4096, 16384} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			entries := pathFixtures(n, false)
			var c Caches
			paths := make([]string, n)
			for i := range entries {
				listedBench(&c, &entries[i])
				paths[i] = entries[i].dir + "/" + entries[i].name
			}
			shown := func(string) bool { return true }
			for i := range entries {
				if p, ok := c.locate(nil, entries[i].st.Ino, shown); !ok || p != paths[i] {
					b.Fatalf("first resolution: %q, %t", p, ok)
				}
			}
			b.ResetTimer()
			for i := range b.N {
				j := i % n
				if p, ok := c.locate(nil, entries[j].st.Ino, shown); !ok || p != paths[j] {
					b.Fatalf("repeated resolution: %q, %t", p, ok)
				}
			}
		})
	}
}

// Include the visibility check used by a frontend resolving a handle.
func BenchmarkCompactLocateWithLstat(b *testing.B) {
	repo, dir := repository(b)
	entries := pathFixtures(1024, false)
	paths := make([]string, len(entries))
	for i := range paths {
		paths[i] = "node_modules/" + entries[i].dir + "/" + entries[i].name
		writeTestFile(b, filepath.Join(dir, paths[i]), "x")
	}
	base, _ := createTestBase(b, repo, nil)
	cache := base.TakeCaches("c1")
	cache.Wait()
	v := base.Bottom(cache).(bottom)
	ids := make([]ident.ID, len(paths))
	for i, p := range paths {
		fi, err := v.Lstat(p)
		if err != nil {
			b.Fatal(err)
		}
		id, ok := ident.Of(fi)
		if !ok || id.Space() != ident.State {
			b.Fatal(id)
		}
		ids[i] = id
	}
	for _, n := range []int{1, len(ids)} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for i := range n {
				if p, ok := v.Locate(ids[i]); !ok || p != paths[i] {
					b.Fatalf("first resolution: %q, %t", p, ok)
				}
			}
			b.ResetTimer()
			for i := range b.N {
				j := i % n
				got, ok := v.Locate(ids[j])
				if !ok || got != paths[j] {
					b.Fatal(got)
				}
			}
		})
	}
}
