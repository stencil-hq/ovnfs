package overlay

import (
	"os"
	"testing"
)

func TestUsageLeavesColdLayerCold(t *testing.T) {
	sf := newStoredFixture(t)
	must(t, sf.layer.Store(sf.ids, "tree", sf.blobs))
	l, err := RestoreLayer(sf.dir, sf.layer.Metadata(), sf.blobs)
	must(t, err)
	l.Cool(1)
	l.Cool(1)
	for range 2 {
		if n, reloadable := l.IndexEntries(); n != 0 || !reloadable {
			t.Fatalf("report loaded the layer: %d entries, reloadable=%t", n, reloadable)
		}
	}
	visited := 0
	must(t, l.Walk(func(string, Entry) error {
		visited++
		return nil
	}))
	l.Cool(1) // walk counts as use
	if n, _ := l.IndexEntries(); n != visited {
		t.Fatalf("hot layer: got %d entries", n)
	}
	l.Cool(1)
	if n, _ := l.IndexEntries(); n != 0 {
		t.Fatal("an idle layer stayed warm because its size was sampled")
	}
}

func TestWriteBytesTracksSpillAndTruncate(t *testing.T) {
	mem := NewMemory(128<<10, 32<<10, 0)
	f, err := New(t.TempDir(), nil, nil, mem)
	must(t, err)
	check := func(wantCharged bool) {
		t.Helper()
		used, _ := mem.Usage()
		if got := f.WriteBytes(); got != used || (used > 0) != wantCharged {
			t.Fatalf("upper charged %d, shared budget %d, want charged=%t", got, used, wantCharged)
		}
	}
	write(t, f, "file", "payload", os.O_CREATE|os.O_WRONLY)
	check(true)
	if queueHost {
		before := f.WriteBytes()
		must(t, f.Link("file", "alias"))
		check(true)
		must(t, f.Remove("alias"))
		if got := f.WriteBytes(); got != before {
			t.Fatalf("removing one alias changed the charge: %d to %d", before, got)
		}
	}
	write(t, f, "file", "", os.O_TRUNC|os.O_WRONLY)
	check(true)
	must(t, f.Flush())
	check(false)
}
