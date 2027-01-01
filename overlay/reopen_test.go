package overlay

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/ident"
)

// restartManifest writes a stored-only layer without creating thousands of
// source files. Opening and indexing a layer never reads the blobs themselves.
func restartManifest(t testing.TB, files int) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "layer")
	root, _ := ident.New(ident.State, 1)
	m := manifest{Version: manifestVersion, Tree: "tree", Entries: make([]manifestEntry, files+1)}
	m.Entries[0] = manifestEntry{Kind: KindDir, Mode: uint32(os.ModeDir | 0o755), ID: uint64(root)}
	for i := range files {
		id, _ := ident.New(ident.State, uint64(i+2))
		m.Entries[i+1] = manifestEntry{Path: strconv.Itoa(i), Kind: KindFile, Mode: 0o644, ID: uint64(id), Blob: "blob"}
	}
	data, err := encodeManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// TestVerifiedLayerOpenAllocations catches building and immediately discarding
// the index, which checking the resident pointer after open would miss. The
// compressed buffer grows, but allocations must not scale with entry count.
func TestVerifiedLayerOpenAllocations(t *testing.T) {
	allocs := func(files int) float64 {
		file := restartManifest(t, files)
		blobs := memBlobs{}
		l, err := OpenLayer(file, blobs)
		must(t, err)
		verified := l.Verification()
		return testing.AllocsPerRun(3, func() {
			reopened, err := OpenLayerCached(file, blobs, verified)
			if err != nil || reopened.Tree() != "tree" {
				t.Fatalf("reopen lost the GC root: %v", err)
			}
		})
	}
	small, large := allocs(128), allocs(4096)
	if large > 2*small {
		t.Fatalf("opening 128 vs 4096 files allocated %g vs %g objects", small, large)
	}
}

// BenchmarkStoredLayerReopen separates an upgrade's validation cost from
// subsequent restarts, including the cost if the layer is used immediately.
func BenchmarkStoredLayerReopen(b *testing.B) {
	const files = 4096
	file := restartManifest(b, files)
	blobs := memBlobs{}
	l, err := OpenLayer(file, blobs)
	if err != nil {
		b.Fatal(err)
	}
	last := strconv.Itoa(files - 1)
	for _, tc := range []struct {
		name, verified string
		lookup         bool
	}{
		{"validate", "", false},
		{"verified", l.Verification(), false},
		{"verified-and-lookup", l.Verification(), true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				r, err := OpenLayerCached(file, blobs, tc.verified)
				if err != nil {
					b.Fatal(err)
				}
				if tc.lookup {
					if blob, ok := r.Blob(last); !ok || blob != "blob" {
						b.Fatalf("lost last entry: %q, %v", blob, ok)
					}
				}
			}
		})
	}
}
