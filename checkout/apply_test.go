package checkout

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/internal/hostfile"
)

// TestApplyConcurrentKeepsEveryEdit checks that checkouts of one folder that
// edit different lines of one file and apply at once all land: each apply
// merges against the folder as the others left it, not the same old content.
func TestApplyConcurrentKeepsEveryEdit(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	const n = 8
	lines := make([]string, n*10)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i)
	}
	dir := folder(t, map[string]string{"shared.txt": strings.Join(lines, "\n") + "\n"})
	for i := range n {
		edited := slices.Clone(lines)
		edited[10*i+5] = fmt.Sprintf("edit by %d", i)
		f.newCheckout(dir, fmt.Sprint("c", i))
		f.put(fmt.Sprint("c", i), "shared.txt", strings.Join(edited, "\n")+"\n")
	}

	var wg sync.WaitGroup
	replies := make([]api.ApplyReply, n)
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			replies[i], errs[i] = f.reg.Apply(context.Background(), api.ApplyArgs{Checkout: fmt.Sprint("c", i)})
		})
	}
	wg.Wait()

	for i := range n {
		if errs[i] != nil || len(replies[i].Conflicts) != 0 {
			t.Errorf("apply c%d = %+v, %v", i, replies[i], errs[i])
		}
	}
	if n := len(f.ls().Snapshots); n != 0 {
		t.Errorf("snapshots after concurrent applies = %d, want 0", n)
	}
	data, err := os.ReadFile(filepath.Join(dir, "shared.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if !strings.Contains(string(data), fmt.Sprintf("\nedit by %d\n", i)) {
			t.Errorf("edit by c%d lost; folder has:\n%s", i, data)
		}
	}
}

// TestApplyAgainStartsFromWhatTheFolderTook checks that a second apply, also
// after a restart, merges against the versions the first one brought into the
// folder: a line applied and then edited again does not conflict with itself,
// a file the user changed back stays as they left it, and a file deleted and
// then created again arrives.
func TestApplyAgainStartsFromWhatTheFolderTook(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"again.txt": "one\ntwo\nthree\n", "reverted.txt": "old\n", "back.txt": "first\n"})
	f.newCheckout(dir, "c")
	f.put("c", "again.txt", "one\nTWO\nthree\n")
	f.put("c", "reverted.txt", "new\n")
	f.remove("c", "back.txt")
	ctx := context.Background()
	first, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c"})
	if err != nil || len(first.Applied) != 3 || len(first.Conflicts) != 0 {
		t.Fatalf("first apply = %+v, %v", first, err)
	}

	f.put("c", "again.txt", "one\nTWO again\nthree\n")
	write(t, filepath.Join(dir, "reverted.txt"), "old\n")
	f.put("c", "back.txt", "second\n")
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	second, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c"})
	if err != nil {
		t.Fatal(err)
	}
	want := []api.Change{{Path: "again.txt", Status: "M"}, {Path: "back.txt", Status: "A"}}
	if !slices.Equal(second.Applied, want) || len(second.Merged) != 0 || len(second.Conflicts) != 0 {
		t.Fatalf("second apply = %+v, want applied %v", second, want)
	}
	for p, want := range map[string]string{"again.txt": "one\nTWO again\nthree\n", "reverted.txt": "old\n", "back.txt": "second\n"} {
		if data, err := os.ReadFile(filepath.Join(dir, p)); err != nil || string(data) != want {
			t.Errorf("folder %s = %q, %v; want %q", p, data, err, want)
		}
	}
}

// TestApplyAtomicWritesAllOrNothing checks that an atomic apply with one
// conflicting path writes no path at all, keeps no snapshot and records
// nothing, so that once the conflict is gone the same apply brings everything.
func TestApplyAtomicWritesAllOrNothing(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"clean.txt": "old\n", "both.txt": "one\ntwo\n"})
	f.newCheckout(dir, "c")
	f.put("c", "clean.txt", "new\n")
	f.put("c", "both.txt", "one\nmine\n")
	write(t, filepath.Join(dir, "both.txt"), "one\nthe user's\n")
	ctx := context.Background()

	refused, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c", Atomic: true})
	if err != nil || !refused.Refused || len(refused.Conflicts) != 1 || refused.Conflicts[0].Path != "both.txt" {
		t.Fatalf("atomic apply over a conflict = %+v, %v", refused, err)
	}
	for p, want := range map[string]string{"clean.txt": "old\n", "both.txt": "one\nthe user's\n"} {
		if data, err := os.ReadFile(filepath.Join(dir, p)); err != nil || string(data) != want {
			t.Errorf("refused apply left %s = %q, %v; want %q", p, data, err, want)
		}
	}
	if n := len(f.ls().Snapshots); n != 0 {
		t.Errorf("snapshots after a refused apply = %d, want 0", n)
	}

	write(t, filepath.Join(dir, "both.txt"), "one\ntwo\n")
	applied, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c", Atomic: true})
	if err != nil || applied.Refused || len(applied.Applied) != 2 || len(applied.Conflicts) != 0 {
		t.Fatalf("atomic apply without a conflict = %+v, %v", applied, err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "both.txt")); string(data) != "one\nmine\n" {
		t.Errorf("both.txt = %q", data)
	}
}

// TestApplyDryRunKeepsNoSnapshot checks that a dry run reports the same changes
// as a real apply but leaves no snapshot behind to hold the checkout's layers.
func TestApplyDryRunKeepsNoSnapshot(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"a.txt": "a"})
	f.newCheckout(dir, "c")
	f.put("c", "a.txt", "edit")
	ctx := context.Background()

	dry, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c", DryRun: true})
	if err != nil {
		t.Fatalf("apply --dry-run: %v", err)
	}
	if n := len(f.ls().Snapshots); n != 0 {
		t.Errorf("snapshots after a dry run = %d, want 0", n)
	}
	if len(dry.Applied) != 1 || dry.Applied[0].Path != "a.txt" {
		t.Errorf("dry run applied = %+v, want a.txt", dry.Applied)
	}

	real, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c"})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(real.Applied) != 1 || real.Applied[0].Path != "a.txt" {
		t.Errorf("apply = %+v, want a.txt", real)
	}
	if n := len(f.ls().Snapshots); n != 0 {
		t.Errorf("snapshots after apply = %d, want 0", n)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(data) != "edit" {
		t.Errorf("source after apply = %q, %v; want edit", data, err)
	}
}

// TestApplyReplacesHeldAndReadOnlyFiles checks that apply overwrites folder
// files as a Unix rename does, where Windows' plain rename refuses a read-only
// file or one another process holds open sharing delete access.
func TestApplyReplacesHeldAndReadOnlyFiles(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"held.txt": "old", "readonly.txt": "old"})
	f.newCheckout(dir, "c")
	f.put("c", "held.txt", "new")
	f.put("c", "readonly.txt", "new")
	if err := os.Chmod(filepath.Join(dir, "readonly.txt"), 0o444); err != nil {
		t.Fatal(err)
	}
	held, err := hostfile.Open(filepath.Join(dir, "held.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	if _, err := f.reg.Apply(context.Background(), api.ApplyArgs{Checkout: "c"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, name := range []string{"held.txt", "readonly.txt"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "new" {
			t.Errorf("%s after apply = %q, %v; want new", name, data, err)
		}
	}
}

// TestApplyPreservesOtherSnapshots verifies the transient snapshot is the only
// one released, and previously created snapshots remain usable.
func TestApplyPreservesOtherSnapshots(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"a.txt": "base"})
	f.newCheckout(dir, "c")
	f.put("c", "a.txt", "first")
	ctx := context.Background()
	snap, err := f.reg.Snap(ctx, api.SnapArgs{Checkout: "c", Wait: true})
	if err != nil {
		t.Fatal(err)
	}
	f.put("c", "a.txt", "second")
	if _, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c"}); err != nil {
		t.Fatal(err)
	}
	snapshots := f.ls().Snapshots
	if len(snapshots) != 1 || snapshots[0].ID != snap.Snapshot.ID {
		t.Fatalf("snapshots after apply = %+v, want only %s", snapshots, snap.Snapshot.ID)
	}
	if _, err := f.reg.New(ctx, api.NewArgs{Name: "view", Snapshot: snap.Snapshot.ID}); err != nil {
		t.Fatal(err)
	}
	if got := f.read("view", "a.txt"); got != "first" {
		t.Errorf("snapshot content = %q, want first", got)
	}
	if got := f.read("c", "a.txt"); got != "second" {
		t.Errorf("checkout content = %q, want second", got)
	}
}

// TestApplyConflictKeepsSnapshot checks that an unresolved apply retains its
// snapshot even though conflicts are reported in the reply rather than an error.
func TestApplyConflictKeepsSnapshot(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"a.txt": "base\x00"})
	f.newCheckout(dir, "c")
	f.put("c", "a.txt", "checkout\x00")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("source\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	reply, err := f.reg.Apply(context.Background(), api.ApplyArgs{Checkout: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.Conflicts) != 1 || reply.Conflicts[0].Path != "a.txt" {
		t.Fatalf("apply conflicts = %+v, want a.txt", reply.Conflicts)
	}
	snapshots := f.ls().Snapshots
	if len(snapshots) != 1 {
		t.Fatalf("snapshots after conflicted apply = %+v, want one", snapshots)
	}
	if _, err := f.reg.New(context.Background(), api.NewArgs{Name: "view", Snapshot: snapshots[0].ID}); err != nil {
		t.Fatal(err)
	}
	if got := f.read("view", "a.txt"); got != "checkout\x00" {
		t.Errorf("snapshot content = %q, want checkout", got)
	}
}

// TestApplyFailureKeepsSnapshot checks that a failure after hashing preserves
// the apply snapshot for inspection.
func TestApplyFailureKeepsSnapshot(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"a.txt": "base"})
	f.newCheckout(dir, "c")
	f.put("c", "a.txt", "edit")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.Apply(context.Background(), api.ApplyArgs{Checkout: "c"}); err == nil {
		t.Fatal("apply with invalid source succeeded")
	}
	snapshots := f.ls().Snapshots
	if len(snapshots) != 1 {
		t.Fatalf("snapshots after failed apply = %+v, want one", snapshots)
	}
	if _, err := f.reg.New(context.Background(), api.NewArgs{Name: "view", Snapshot: snapshots[0].ID}); err != nil {
		t.Fatal(err)
	}
	if got := f.read("view", "a.txt"); got != "edit" {
		t.Errorf("snapshot content = %q, want edit", got)
	}
}

// TestApplyDryRunCanceledKeepsNoSnapshot checks that a dry run canceled while it
// waits for its snapshot's tree still leaves no snapshot behind.
func TestApplyDryRunCanceledKeepsNoSnapshot(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hashed := make(chan struct{})
	defer close(hashed)
	f.reg.config.Emit = func(e Event) {
		switch e.Name {
		case "snapshotted":
			cancel() // the snapshot exists; its tree is not known yet
		case "hashed":
			<-hashed // hold the tree back until the dry run has returned
		}
	}
	dir := folder(t, map[string]string{"a.txt": "a"})
	f.newCheckout(dir, "c")
	f.put("c", "a.txt", "edit")

	_, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c", DryRun: true})
	var public *Error
	if !errors.As(err, &public) || public.Code != "unavailable" {
		t.Fatalf("canceled apply --dry-run: %v", err)
	}
	if n := len(f.ls().Snapshots); n != 0 {
		t.Errorf("snapshots after a canceled dry run = %d, want 0", n)
	}
}

// chmod sets a checkout file's mode through the overlay.
func (f *fixture) chmod(checkout, p string, mode os.FileMode) {
	f.t.Helper()
	var s Session
	if err := f.reg.Enter(checkout, &s); err != nil {
		f.t.Fatal(err)
	}
	defer s.Done()
	if err := s.FS.Chmod(p, mode); err != nil {
		f.t.Fatal(err)
	}
}

// checkHostFile checks a folder file's text and whether it is executable.
func checkHostFile(t *testing.T, name, data string, exec bool) {
	t.Helper()
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(name)
	if err != nil || string(got) != data || info.Mode()&0o100 != 0 != exec {
		t.Errorf("%s = %q, mode %v, %v; want %q, executable %t", filepath.Base(name), got, info.Mode(), err, data, exec)
	}
}

// TestApplyMergesTheExecutableBit checks that apply merges a file's mode
// three-way, apart from its content: the checkout's chmod arrives although the
// folder edited the text, which is then all the folder's merge has to add.
func TestApplyMergesTheExecutableBit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("NTFS has no executable bit")
	}
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"add.sh": "old\n", "drop.sh": "old\n", "both.sh": "1\n2\n3\n"})
	if err := os.Chmod(filepath.Join(dir, "drop.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.newCheckout(dir, "c")
	f.put("c", "new.sh", "x\n")
	f.chmod("c", "new.sh", 0o755)
	write(t, filepath.Join(dir, "new.sh"), "x\n")
	f.chmod("c", "add.sh", 0o755)
	f.chmod("c", "drop.sh", 0o644)
	f.put("c", "both.sh", "ONE\n2\n3\n")
	f.chmod("c", "both.sh", 0o755)
	write(t, filepath.Join(dir, "add.sh"), "folder\n")
	write(t, filepath.Join(dir, "drop.sh"), "folder\n")
	write(t, filepath.Join(dir, "both.sh"), "1\n2\nTHREE\n")
	ctx := context.Background()
	want := []string{"add.sh", "both.sh", "drop.sh", "new.sh"}

	dry, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c", DryRun: true})
	if err != nil || !slices.Equal(dry.Merged, want) || len(dry.Conflicts) != 0 {
		t.Fatalf("dry run = %+v, %v; want merged %v", dry, err, want)
	}
	checkHostFile(t, filepath.Join(dir, "add.sh"), "folder\n", false)
	reply, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c"})
	if err != nil || !slices.Equal(reply.Merged, want) || len(reply.Conflicts) != 0 {
		t.Fatalf("apply = %+v, %v; want merged %v", reply, err, want)
	}
	checkHostFile(t, filepath.Join(dir, "add.sh"), "folder\n", true)
	checkHostFile(t, filepath.Join(dir, "drop.sh"), "folder\n", false)
	checkHostFile(t, filepath.Join(dir, "both.sh"), "ONE\n2\nTHREE\n", true)
	checkHostFile(t, filepath.Join(dir, "new.sh"), "x\n", true)
	again, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "c"})
	if err != nil || len(again.Applied) != 0 || len(again.Merged) != 0 || len(again.Conflicts) != 0 {
		t.Errorf("second apply = %+v, %v; want nothing", again, err)
	}
}

// TestApplyKeepsTheFoldersExecutableBit checks that content an apply brings
// into a file does not undo a chmod made in the folder.
func TestApplyKeepsTheFoldersExecutableBit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("NTFS has no executable bit")
	}
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"run.sh": "old\n"})
	f.newCheckout(dir, "c")
	f.put("c", "run.sh", "new\n")
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	reply, err := f.reg.Apply(context.Background(), api.ApplyArgs{Checkout: "c"})
	if err != nil || len(reply.Conflicts) != 0 {
		t.Fatalf("apply = %+v, %v", reply, err)
	}
	checkHostFile(t, filepath.Join(dir, "run.sh"), "new\n", true)
}
