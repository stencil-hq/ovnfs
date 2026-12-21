package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/overlay"
)

// enforcedPerms skips tests whose failure needs the OS to refuse unlinking or
// writing in an unwritable directory, which neither root nor Windows does.
func enforcedPerms(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not stop removal here")
	}
}

// lockedDir creates dir/locked with a file and a nested directory below it, then
// takes write access from both, as a build tree's read-only output does.
func lockedDir(t *testing.T, dir string) {
	t.Helper()
	write(t, filepath.Join(dir, "locked", "f.txt"), "x")
	write(t, filepath.Join(dir, "locked", "sub", "g.txt"), "y")
	for _, d := range []string{filepath.Join(dir, "locked", "sub"), filepath.Join(dir, "locked")} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRemoveTreeUnlocksDirsWithoutLeavingTheTree checks that removeTree deletes a
// tree with unwritable and unreadable directories, and that a symlink in it to an
// unwritable directory outside is removed as a link, the target left untouched.
func TestRemoveTreeUnlocksDirsWithoutLeavingTheTree(t *testing.T) {
	enforcedPerms(t)
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, filepath.Join(outside, "keep.txt"), "keep")
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(outside, 0o700) })
	tree := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(tree, "locked"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{filepath.Join(tree, "out"), filepath.Join(tree, "locked", "out")} {
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
	}
	lockedDir(t, tree)
	if err := os.Chmod(filepath.Join(tree, "locked", "sub"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Chmod(filepath.Join(tree, "locked", "sub"), 0o700)
		os.Chmod(filepath.Join(tree, "locked"), 0o700)
	})

	if err := removeTree(tree); err != nil {
		t.Fatalf("removeTree = %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("tree survived: %v", err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Fatalf("symlink target after removal: %v, %v; want mode 0500", info, err)
	}
	if data, err := os.ReadFile(filepath.Join(outside, "keep.txt")); err != nil || string(data) != "keep" {
		t.Fatalf("symlink target's file after removal: %q, %v", data, err)
	}
}

func TestRmIfID(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	dir := folder(t, map[string]string{"a": "base"})
	first := f.newCheckout(dir, "work").Checkout
	if first.ID == "" {
		t.Fatal("new did not return a checkout id")
	}
	if err := f.reg.Rm(ctx, api.RmArgs{Checkout: first.Name, IfID: first.ID}); err != nil {
		t.Fatal(err)
	}

	replacement := f.newCheckout(dir, first.Name).Checkout
	f.put(replacement.Name, "keep", "replacement data")
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()

	listed := f.ls().Checkouts
	if len(listed) != 1 || listed[0].ID != replacement.ID {
		t.Fatalf("ls after reopening = %+v, want checkout %s with id %q", listed, replacement.Name, replacement.ID)
	}
	err := f.reg.Rm(ctx, api.RmArgs{Checkout: replacement.Name, IfID: first.ID})
	if !isCode(err, "conflict") {
		t.Fatalf("rm with stale id = %v, want conflict", err)
	}
	if got := f.read(replacement.Name, "keep"); got != "replacement data" {
		t.Fatalf("replacement data after refused rm = %q", got)
	}
	if err := f.reg.Rm(ctx, api.RmArgs{Checkout: replacement.Name, IfID: replacement.ID}); err != nil {
		t.Fatal(err)
	}
	if listed = f.ls().Checkouts; len(listed) != 0 {
		t.Fatalf("checkout survived rm with its current id: %+v", listed)
	}
}

// TestTouchAlwaysAdvances checks that every change moves Touched on, also
// changes within the clock's resolution of each other or of the time Touched
// last reported, so that rm --if-touched sees each one.
func TestTouchAlwaysAdvances(t *testing.T) {
	f := newFixture(t)
	f.newCheckout(folder(t, map[string]string{"a": "base"}), "c")
	var s Session
	if err := f.reg.Enter("c", &s); err != nil {
		t.Fatal(err)
	}
	defer s.Done()
	last := f.reg.touched(s.record)
	for i := range 1000 {
		s.Touch()
		now := f.reg.touched(s.record)
		if !now.After(last) {
			t.Fatalf("change %d left Touched at %v, was %v", i, now, last)
		}
		last = now
	}
}

// touch changes a checkout's file as a file call through its folder does.
func (f *fixture) touch(name, p, data string) {
	f.t.Helper()
	f.put(name, p, data)
	var s Session
	if err := f.reg.Enter(name, &s); err != nil {
		f.t.Fatal(err)
	}
	s.Touch()
	s.Done()
}

// lsTouched is checkout name's Touched as a client decodes it from ls --json.
func (f *fixture) lsTouched(name string) time.Time {
	f.t.Helper()
	data, err := json.Marshal(f.ls())
	if err != nil {
		f.t.Fatal(err)
	}
	var reply api.LsReply
	if err := json.Unmarshal(data, &reply); err != nil {
		f.t.Fatal(err)
	}
	for _, c := range reply.Checkouts {
		if c.Name == name {
			return c.Touched
		}
	}
	f.t.Fatalf("no checkout %s in ls", name)
	return time.Time{}
}

// TestRmIfTouched checks that rm with the Touched a caller read refuses, as a
// conflict that names the change and keeps the checkout's files, once the
// checkout changed since, and removes it while it did not.
func TestRmIfTouched(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.newCheckout(folder(t, map[string]string{"a": "base"}), "work")
	f.touch("work", "a", "inspected")
	inspected := f.lsTouched("work")
	f.touch("work", "late", "written after the inspection")

	err := f.reg.Rm(ctx, api.RmArgs{Checkout: "work", IfTouched: inspected})
	if coded, ok := errors.AsType[*Error](err); !ok || coded.Code != "conflict" || !strings.Contains(coded.Message, "has changed since") {
		t.Fatalf("rm of a checkout changed since its Touched was read = %v, want the change conflict", err)
	}
	if got := f.read("work", "late"); got != "written after the inspection" {
		t.Fatalf("late write after the refused rm = %q", got)
	}
	if err := f.reg.Rm(ctx, api.RmArgs{Checkout: "work", IfTouched: f.lsTouched("work")}); err != nil {
		t.Fatalf("rm with the current Touched = %v", err)
	}
	if listed := f.ls().Checkouts; len(listed) != 0 {
		t.Fatalf("checkout survived rm with its current Touched: %+v", listed)
	}
}

// TestRmIfTouchedSeesGitChanges checks that a commit, which git writes outside
// the checkout's folder, after the caller read Touched makes rm refuse for the
// change rather than for the commit, and that checking the commits a removal
// keeps does not count as a change.
func TestRmIfTouchedSeesGitChanges(t *testing.T) {
	ctx := context.Background()
	f := newLandFixture(t, "HEAD")
	if err := f.reg.Rm(ctx, api.RmArgs{Checkout: "work", KeepCommits: true, IfTouched: f.lsTouched("work")}); err != nil {
		t.Fatalf("rm keeping commits with the current Touched = %v", err)
	}

	f = newLandFixture(t, "HEAD")
	inspected := f.lsTouched("work")
	f.commit("after the inspection", map[string]string{"a.txt": "A\n"})
	err := f.reg.Rm(ctx, api.RmArgs{Checkout: "work", KeepCommits: true, IfTouched: inspected})
	if coded, ok := errors.AsType[*Error](err); !ok || coded.Code != "conflict" || !strings.Contains(coded.Message, "has changed since") {
		t.Fatalf("rm of a checkout committed in since its Touched was read = %v, want the change conflict", err)
	}
	if len(f.ls().Checkouts) != 1 {
		t.Fatal("the refused removal removed the checkout")
	}
}

// TestDropIfUnused checks that ls names the checkouts and snapshots that sit
// on each snapshot, past dropped ones; that a plain drop releases a snapshot
// they sit on while they keep their files; and that drop --if-unused refuses
// while any is left and drops the snapshot once none is.
func TestDropIfUnused(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.newCheckout(folder(t, map[string]string{"a": "base"}), "app")
	f.put("app", "a", "first")
	snap := func() string {
		reply, err := f.reg.Snap(ctx, api.SnapArgs{Checkout: "app", Wait: true})
		if err != nil {
			t.Fatal(err)
		}
		return reply.Snapshot.ID
	}
	deps := func(id string) ([]string, []string) {
		for _, s := range f.ls().Snapshots {
			if s.ID == id {
				return s.DependentCheckouts, s.DependentSnapshots
			}
		}
		t.Fatalf("no snapshot %s in ls", id)
		return nil, nil
	}
	first := snap()
	if checkouts, snapshots := deps(first); !slices.Equal(checkouts, []string{"app"}) || snapshots != nil {
		t.Fatalf("dependents of %s = %v, %v; want checkout app", first, checkouts, snapshots)
	}
	err := f.reg.Drop(ctx, api.DropArgs{Snapshot: first, IfUnused: true})
	if coded, ok := errors.AsType[*Error](err); !ok || coded.Code != "conflict" || !strings.Contains(coded.Message, "checkout app") {
		t.Fatalf("drop --if-unused of the snapshot app sits on = %v, want a conflict naming app", err)
	}

	if _, err := f.reg.New(ctx, api.NewArgs{Snapshot: first, Name: "child"}); err != nil {
		t.Fatal(err)
	}
	f.put("app", "a", "second")
	second := snap()
	if checkouts, snapshots := deps(first); !slices.Equal(checkouts, []string{"child"}) || !slices.Equal(snapshots, []string{second}) {
		t.Fatalf("dependents of %s = %v, %v; want checkout child and snapshot %s", first, checkouts, snapshots, second)
	}
	if err := f.reg.Drop(ctx, api.DropArgs{Snapshot: second}); err != nil {
		t.Fatal(err)
	}
	if got := f.read("app", "a"); got != "second" {
		t.Fatalf("app after dropping the snapshot it sits on reads %q", got)
	}
	if checkouts, snapshots := deps(first); !slices.Equal(checkouts, []string{"app", "child"}) || snapshots != nil {
		t.Fatalf("dependents of %s past dropped %s = %v, %v; want checkouts app and child", first, second, checkouts, snapshots)
	}

	for _, name := range []string{"app", "child"} {
		if err := f.reg.Rm(ctx, api.RmArgs{Checkout: name, StickySnapshots: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.reg.Drop(ctx, api.DropArgs{Snapshot: first, IfUnused: true}); err != nil {
		t.Fatalf("drop --if-unused of a snapshot nothing sits on = %v", err)
	}
	if left := f.ls().Snapshots; len(left) != 0 {
		t.Fatalf("snapshots left = %+v", left)
	}
}

// TestRmRemovesUnwritableDirs checks that rm of a checkout whose upper holds an
// unwritable directory with files removes the upper and succeeds, rather than
// failing after the checkout left the manifest and leaving the upper an orphan,
// and that the upper is deleted for good while the registry serves.
func TestRmRemovesUnwritableDirs(t *testing.T) {
	enforcedPerms(t)
	f := newFixture(t)
	f.newCheckout(folder(t, map[string]string{"a": "base"}), "c")
	upper := f.reg.upperPath("c")
	lockedDir(t, upper)
	t.Cleanup(func() {
		os.Chmod(filepath.Join(upper, "locked", "sub"), 0o700)
		os.Chmod(filepath.Join(upper, "locked"), 0o700)
	})
	if err := f.reg.Rm(context.Background(), api.RmArgs{Checkout: "c"}); err != nil {
		t.Fatalf("rm = %v", err)
	}
	if _, err := os.Lstat(upper); !os.IsNotExist(err) {
		t.Fatalf("upper survived rm: %v", err)
	}
	if ls := f.ls(); len(ls.Checkouts) != 0 {
		t.Fatalf("checkouts after rm = %+v", ls.Checkouts)
	}
	f.awaitTrash("uppers-c")
}

// TestOpenReclaimsOrphanWithUnwritableDir checks that an orphaned upper holding
// an unwritable directory leaves its place at open and is deleted while the
// registry serves, and the checkouts kept.
func TestOpenReclaimsOrphanWithUnwritableDir(t *testing.T) {
	enforcedPerms(t)
	f := newFixture(t)
	f.newCheckout(folder(t, map[string]string{"a": "base"}), "live")
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(f.state, "uppers", "gone")
	lockedDir(t, orphan)
	f.open()
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan upper survived open: %v", err)
	}
	f.awaitTrash("uppers-gone")
	if ls := f.ls(); len(ls.Checkouts) != 1 || ls.Checkouts[0].Name != "live" {
		t.Fatalf("checkouts after open = %+v", ls.Checkouts)
	}
}

// TestOpenSurvivesUndeletableOrphan checks that one orphan that cannot be removed
// at all (here its parent directory is read-only) is reported as a fault, the
// registry still opens with its checkouts instead of exiting before it serves,
// and the orphan's name stays taken so no new checkout inherits its files.
func TestOpenSurvivesUndeletableOrphan(t *testing.T) {
	enforcedPerms(t)
	f := newFixture(t)
	f.newCheckout(folder(t, map[string]string{"a": "base"}), "live")
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	uppers := filepath.Join(f.state, "uppers")
	if err := os.Mkdir(filepath.Join(uppers, "stuck"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(uppers, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(uppers, 0o700) })

	var mu sync.Mutex
	var faults []string
	reg, err := Open(Config{State: f.state, Mount: f.mount, Node: "n_stuck", Memory: overlay.NewMemory(64<<20, 1<<20, 0), BlobCache: 64 << 20,
		Emit: func(e Event) {
			if e.Name == "fault" {
				mu.Lock()
				faults = append(faults, e.Payload.(map[string]any)["message"].(string))
				mu.Unlock()
			}
		}})
	if err != nil {
		t.Fatalf("open with an undeletable orphan = %v", err)
	}
	f.reg = reg
	if ls := f.ls(); len(ls.Checkouts) != 1 || ls.Checkouts[0].Name != "live" {
		t.Fatalf("checkouts after open = %+v", ls.Checkouts)
	}
	eventually(t, "no fault names the orphan", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range faults {
			if strings.Contains(m, "uppers/stuck") {
				return true
			}
		}
		return false
	})
	if _, err := os.Lstat(filepath.Join(uppers, "stuck")); err != nil {
		t.Fatalf("undeletable orphan: %v", err)
	}
	if err := os.Chmod(uppers, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = f.reg.New(context.Background(), api.NewArgs{Dir: folder(t, map[string]string{"a": "base"}), Name: "stuck"})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("new checkout over the kept orphan's name = %v; want already exists", err)
	}
}

// TestRemoveReleasesFreezeBeforeChanged checks that a file call that found a
// checkout just before its removal froze it fails as soon as the removal has
// retired it, not only once the file server has been told. The SMB server's
// retire waits for clients to acknowledge cache breaks; a client request
// waiting here while holding a handle lock kept those acknowledgements from
// ever arriving, and the whole share hung.
func TestRemoveReleasesFreezeBeforeChanged(t *testing.T) {
	f := newFixture(t)
	f.newCheckout(folder(t, map[string]string{"a": "base"}), "busy")
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	late := make(chan error, 1)
	verdict := make(chan error, 1)
	reg, err := Open(Config{State: f.state, Mount: f.mount, Node: "n_freeze", Memory: overlay.NewMemory(64<<20, 1<<20, 0), BlobCache: 64 << 20,
		Changed: func(name string, added bool) {
			if added || name != "busy" {
				return
			}
			// As the file server does, wait on the call queued behind the freeze.
			select {
			case err := <-late:
				verdict <- err
			case <-time.After(5 * time.Second):
				verdict <- nil
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	f.reg = reg
	var inFlight Session
	if err := reg.Enter("busy", &inFlight); err != nil {
		t.Fatal(err)
	}
	reg.mu.RLock()
	h := reg.checkouts["busy"]
	reg.mu.RUnlock()
	removed := make(chan error, 1)
	go func() { removed <- reg.Rm(context.Background(), api.RmArgs{Checkout: "busy"}) }()
	// A writer queued for the freeze lock makes TryRLock fail: Rm now waits for
	// the in-flight call.
	for deadline := time.Now().Add(5 * time.Second); h.freeze.TryRLock(); {
		h.freeze.RUnlock()
		if time.Now().After(deadline) {
			inFlight.Done()
			t.Fatal("rm never waited for the file call")
		}
		time.Sleep(time.Millisecond)
	}
	// A second call finds the checkout and queues on the freeze behind it. The
	// pause only lets it find the checkout first; one that finds it already gone
	// fails at once, so a late call cannot fail the test.
	go func() {
		var s Session
		err := reg.Enter("busy", &s)
		if err == nil {
			s.Done()
		}
		late <- err
	}()
	time.Sleep(100 * time.Millisecond)
	inFlight.Done()
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	err = <-verdict
	if err == nil {
		t.Fatal("a file call queued on the removed checkout stayed blocked while the file server retired it")
	}
	if public, ok := err.(*Error); !ok || public.Code != "not_found" {
		t.Fatalf("file call on the removed checkout = %v; want not_found", err)
	}
}

// TestRemovedRunsBeforeNameReuse checks the Removed callback runs before a
// removed checkout's name can be reserved again, and that once it returns the
// name can be reused for a valid new checkout.
func TestRemovedRunsBeforeNameReuse(t *testing.T) {
	f := newFixture(t)
	oldDir := folder(t, map[string]string{"old.txt": "old\n"})
	f.newCheckout(oldDir, "reuse")
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	entered := make(chan string, 1)
	release := make(chan struct{})
	calls := make(chan string, 4)
	reg, err := Open(Config{State: f.state, Mount: f.mount, Node: "n_remove_order", Memory: overlay.NewMemory(64<<20, 1<<20, 0), BlobCache: 64 << 20,
		Removed: func(name string) {
			calls <- name
			entered <- name
			<-release
		}})
	if err != nil {
		t.Fatal(err)
	}
	f.reg = reg
	done := make(chan error, 1)
	go func() { done <- reg.Rm(context.Background(), api.RmArgs{Checkout: "reuse"}) }()
	select {
	case name := <-entered:
		if name != "reuse" {
			t.Fatalf("Removed called for %q, want reuse", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the Removed callback")
	}
	newDir := folder(t, map[string]string{"new.txt": "new\n"})
	if _, err := reg.New(context.Background(), api.NewArgs{Dir: newDir, Name: "reuse"}); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Fatalf("create during invalidation = %v, want already exists", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if name := <-calls; name != "reuse" {
		t.Fatalf("Removed called for %q, want reuse", name)
	}
	select {
	case name := <-calls:
		t.Fatalf("duplicate Removed call for %q", name)
	default:
	}
	if _, err := reg.New(context.Background(), api.NewArgs{Dir: newDir, Name: "reuse"}); err != nil {
		t.Fatalf("create after invalidation: %v", err)
	}
	if got := f.read("reuse", "new.txt"); got != "new\n" {
		t.Fatalf("recreated checkout new.txt = %q", got)
	}
	if got := f.read("reuse", "old.txt"); got != "<absent>" {
		t.Fatalf("recreated checkout still reads old.txt = %q", got)
	}
}
