//go:build linux

package watch

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestSkippedDirsAreNotWatched leaves a directory the skip function names
// unwatched, with everything below it, also when it appears after the add.
func TestSkippedDirsAreNotWatched(t *testing.T) {
	var r recorder
	w := start(t, r.fn)
	w.SetSkip(func(p string) bool { return filepath.Base(p) == "deep" })
	dir := tempDir(t)
	mkdir(t, filepath.Join(dir, "kept", "sub"))
	mkdir(t, filepath.Join(dir, "deep", "sub"))
	add(t, w, dir)
	watched := func() int {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.wds)
	}
	if got := watched(); got != 3 { // dir, kept, kept/sub
		t.Errorf("watches after the add = %d, want 3", got)
	}
	r.reset()
	write(t, filepath.Join(dir, "deep", "sub", "f"), "")
	write(t, filepath.Join(dir, "kept", "sub", "f"), "")
	r.waitFor(t, filepath.Join(dir, "kept", "sub", "f"))
	mkdir(t, filepath.Join(dir, "kept", "deep", "more"))
	r.waitFor(t, filepath.Join(dir, "kept", "deep"))
	write(t, filepath.Join(dir, "kept", "deep", "more", "g"), "")
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	for _, p := range r.snapshot() {
		if strings.Contains(p, "deep"+string(filepath.Separator)+"sub") || strings.HasSuffix(p, "g") {
			t.Errorf("a change in a skipped directory was reported: %s", p)
		}
	}
	if got := watched(); got != 3 {
		t.Errorf("watches at the end = %d, want 3", got)
	}

	// A rule learned after the add drops the watches it names.
	mkdir(t, filepath.Join(dir, "late", "x"))
	r.waitFor(t, filepath.Join(dir, "late"))
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	if got := watched(); got != 5 {
		t.Fatalf("watches with late = %d, want 5", got)
	}
	w.SetSkip(func(p string) bool { b := filepath.Base(p); return b == "deep" || b == "late" })
	r.reset()
	w.SkipNow()
	if got := watched(); got != 3 {
		t.Errorf("watches after SkipNow = %d, want 3 (late and late/x dropped)", got)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	if got := r.snapshot(); len(got) != 0 {
		t.Errorf("a rule that only drops watches reported %v", got)
	}

	// A rule that no longer skips a directory watches it again and reports
	// the top wholly changed: what changed there went unseen.
	w.SetSkip(func(p string) bool { return filepath.Base(p) == "late" })
	w.SkipNow()
	if got := watched(); got != 7 { // dir, kept, kept/sub, deep, deep/sub, kept/deep, kept/deep/more
		t.Errorf("watches after the rule let deep go = %d, want 7", got)
	}
	r.waitFor(t, dir)
	r.reset()
	write(t, filepath.Join(dir, "deep", "sub", "h"), "")
	r.waitFor(t, filepath.Join(dir, "deep", "sub", "h"))
}

// TestOverflowWatchesUnannouncedDirs rescans after the kernel queue overflowed
// and dropped the record announcing a new directory.
func TestOverflowWatchesUnannouncedDirs(t *testing.T) {
	data, err := os.ReadFile("/proc/sys/fs/inotify/max_queued_events")
	if err != nil {
		t.Skip(err)
	}
	limit, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || limit > 1<<16 {
		t.Skipf("max_queued_events = %q", data)
	}
	var r recorder
	w := start(t, r.fn)
	dir := tempDir(t)
	add(t, w, dir)
	flood := filepath.Join(dir, "flood")
	mkdir(t, flood)
	r.waitFor(t, flood)
	r.reset()

	// Stall applying while each file queues two records (create, close); the
	// reader may still drain one buffer of up to 2048 before it blocks.
	w.mu.Lock()
	for i := range limit/2 + 2048 {
		write(t, filepath.Join(flood, strconv.Itoa(i)), "")
	}
	late := filepath.Join(dir, "late")
	mkdir(t, late)
	w.mu.Unlock()

	r.waitFor(t, dir)
	write(t, filepath.Join(late, "f"), "")
	r.waitFor(t, filepath.Join(late, "f"))
}
