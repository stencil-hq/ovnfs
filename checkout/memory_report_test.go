package checkout

import (
	"context"
	"slices"
	"testing"

	"github.com/stencil-hq/ovnfs/api"
)

func TestMemoryReportSharedLayer(t *testing.T) {
	f := newFixture(t)
	f.newCheckout(folder(t, map[string]string{"file": "base"}), "app")
	f.put("app", "file", "snapshot")
	snap, err := f.reg.Snap(context.Background(), api.SnapArgs{Checkout: "app", Wait: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.New(context.Background(), api.NewArgs{Snapshot: snap.Snapshot.ID, Name: "child"}); err != nil {
		t.Fatal(err)
	}
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	f.put("child", "private", "data")
	r := f.reg.MemoryReport()
	used, _ := f.reg.config.Memory.Usage()
	if len(r.Checkouts) != 2 || r.Checkouts[0].Name != "child" || used == 0 || r.Checkouts[0].WriteBytes != used || r.Checkouts[1].WriteBytes != 0 {
		t.Fatalf("shared or double-counted private write, total %d: %+v", used, r.Checkouts)
	}
	if len(r.Layers) != 1 || !slices.Equal(r.Layers[0].Checkouts, []string{"app", "child"}) || r.Layers[0].ManifestBytes == 0 {
		t.Fatalf("snapshot not reported exactly once: %+v", r.Layers)
	}
	f.remove("child", "private")
	for _, co := range f.reg.MemoryReport().Checkouts {
		if co.WriteBytes != 0 {
			t.Fatalf("unlink left a charge: %+v", co)
		}
	}
	if got := f.read("app", "file"); got != "snapshot" {
		t.Fatalf("shared layer changed: %q", got)
	}
	for _, name := range []string{"child", "app"} {
		if err := f.reg.Rm(t.Context(), api.RmArgs{Checkout: name, StickySnapshots: true}); err != nil {
			t.Fatal(err)
		}
	}
	kept := f.reg.MemoryReport()
	if len(kept.Checkouts) != 0 || len(kept.Caches) != 0 || len(kept.Layers) != 1 || kept.Layers[0].ID != r.Layers[0].ID || !slices.Equal(kept.Layers[0].Checkouts, []string{}) {
		t.Fatalf("snapshot-only layer or retired checkout misreported: %+v", kept)
	}
}
