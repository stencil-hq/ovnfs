package base

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Reopening many snapshots must not allocate an object per line before the
// server can mount. The older daemon wrote unsorted JSON, one row per file.
func TestHeldRestart(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	const rows = 4096
	for n := range rows {
		i := (n * 31) % rows
		fmt.Fprintf(&buf, `{"p":"node_modules/pkg/%d","i":%d,"s":3,"m":-1,"t":0,"u":"0102030405060708090a0b0c0d0e0f10","a":12}`+"\n", i, i+1)
	}
	buf.WriteString("broken row\r\n")
	buf.WriteString(`{"p":"node_modules/a\u0026b","i":77,"s":4,"m":5,"t":0,"u":"000000000000000000000000000000ff","a":0}`)
	if err := os.WriteFile(filepath.Join(dir, heldFile), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	const snapshots = 32
	allocs := testing.AllocsPerRun(3, func() {
		var opened [snapshots]Caches
		for i := range opened {
			opened[i].dir = dir
			opened[i].heldLoad()
		}
		for i := range opened {
			opened[i].heldFiles.close()
		}
	})
	t.Logf("opening %d snapshots of %d files: %.0f allocations", snapshots, rows, allocs)
	if allocs > 64*snapshots {
		t.Fatalf("startup allocated %.0f times for %d snapshots", allocs, snapshots)
	}
	c := &Caches{dir: dir}
	c.heldLoad()
	defer c.heldFiles.close()
	var wg sync.WaitGroup
	for _, i := range []int{0, 1, 2132, rows - 1} {
		wg.Go(func() {
			e, ok := c.heldFiles.get(fmt.Sprintf("node_modules/pkg/%d", i))
			if !ok || e.ino != uint64(i+1) || e.size != 3 || e.mtime != -1 || e.sum[15] != 16 || e.answered != 12 {
				t.Errorf("entry %d after restart = %+v, %v", i, e, ok)
			}
		})
	}
	wg.Wait()
	if e, ok := c.heldFiles.get("node_modules/a&b"); !ok || e.ino != 77 || e.sum[15] != 255 {
		t.Fatalf("escaped name after malformed record = %+v, %v", e, ok)
	}
}

// A relink can happen while a walk is still taking sums. Keep earlier entries
// addressable as the table spills and the temporary record is published.
func TestHeldAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	var r heldRecord
	if err := r.begin(dir); err != nil {
		t.Fatal(err)
	}
	defer r.close()
	for i := range 2048 {
		if err := r.append(fmt.Sprintf("target/%d", i), heldEntry{ino: uint64(i + 1)}); err != nil {
			t.Fatal(err)
		}
		if i == 999 {
			if err := r.index.seal(dir); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func() {
		t.Helper()
		for _, i := range []int{0, 998, 1000, 2047} {
			if e, ok := r.get(fmt.Sprintf("target/%d", i)); !ok || e.ino != uint64(i+1) {
				t.Fatalf("entry %d = %+v, %v", i, e, ok)
			}
		}
		if _, ok := r.get("target/999"); ok {
			t.Fatal("a forgotten entry came back")
		}
	}
	old, ok := r.get("target/999")
	if !ok {
		t.Fatal("walk lost a file before publishing its record")
	}
	r.forget("target/999")
	r.put("target/999", old) // verification that started before forget
	check()
	if err := r.finish(true); err != nil {
		t.Fatal(err)
	}
	for i := range 2048 {
		p := fmt.Sprintf("target/%d", i)
		if e, ok := r.get(p); ok {
			e.answered = 1
			r.put(p, e)
		}
	}
	check()
}
