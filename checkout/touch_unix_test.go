//go:build !windows

package checkout

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/peer"
	"github.com/stencil-hq/ovnfs/store"
)

func touchPeer(t *testing.T) *net.UnixListener {
	t.Helper()
	// Use a short directory name to keep within macOS's socket path limit.
	dir, err := os.MkdirTemp("", "ovt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "p"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func testTouchRoute(l *net.UnixListener) *api.TouchRoute {
	return &api.TouchRoute{Socket: l.Addr().String(), ID: testTouchID}
}

func noTouchConnection(t *testing.T, l *net.UnixListener) {
	t.Helper()
	if err := l.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	defer l.SetDeadline(time.Time{})
	conn, err := l.AcceptUnix()
	if err == nil {
		conn.Close()
		t.Fatal("unexpected touch connection")
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
}

type touchBefore struct {
	data   string
	absent bool
}

// runTouchPeer handles exactly one connection for the RPC.
func runTouchPeer(t *testing.T, l *net.UnixListener, serve func(*bufio.Reader, io.Writer) error) func() {
	t.Helper()
	done := make(chan error, 1)
	if err := l.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	go func() {
		conn, err := l.AcceptUnix()
		if err == nil {
			defer conn.Close()
			if err = conn.SetDeadline(time.Now().Add(3 * time.Second)); err == nil {
				err = serve(bufio.NewReader(conn), conn)
			}
		}
		done <- err
	}()
	return func() {
		t.Helper()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		noTouchConnection(t, l)
	}
}

// Reconstruct the prior bytes using the collector-visible contents at receipt,
// not a snapshot from around the write. One ACK covers all records. The reader
// must be able to enter the checkout and see a pull's invalidation before ACK.
func recordChanges(t *testing.T, l *net.UnixListener, f *fixture, checkout string, pull bool) func(string, map[string]touchBefore) {
	t.Helper()
	h, err := f.reg.lookupCheckout(checkout)
	if err != nil {
		t.Fatal(err)
	}
	var barriers atomic.Int32
	f.reg.SetWriteBarrier(func(context.Context) (func(), error) {
		barriers.Add(1)
		return func() { barriers.Add(-1) }, nil
	})
	prior := len(f.invalidations())
	current := func(name string) ([]byte, error) {
		if !pull {
			return os.ReadFile(name)
		}
		p, err := filepath.Rel(filepath.Join(f.mount, checkout), name)
		if err != nil {
			return nil, err
		}
		p = filepath.ToSlash(p)
		if !slices.ContainsFunc(f.invalidations()[prior:], func(i invalidation) bool {
			return i.checkout == checkout && slices.Contains(i.paths, p)
		}) {
			return nil, fmt.Errorf("path %s not invalidated before Changes frame", p)
		}
		var session Session
		if err := f.reg.Enter(checkout, &session); err != nil {
			return nil, err
		}
		defer session.Done()
		file, err := session.FS.Open(p)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		return io.ReadAll(file)
	}
	got := map[string]touchBefore{}
	finish := runTouchPeer(t, l, func(r *bufio.Reader, w io.Writer) error {
		records, err := readChanges(r)
		if err != nil {
			return err
		}
		if barriers.Load() != 0 || !h.merge.TryLock() {
			return errors.New("Changes arrived while the merge lock or write barrier was held")
		}
		h.merge.Unlock()
		if !h.freeze.TryRLock() {
			return errors.New("Changes arrived under the freeze lock")
		}
		h.freeze.RUnlock()
		for _, c := range records {
			if _, duplicate := got[c.path]; duplicate {
				return fmt.Errorf("duplicate splice for %s", c.path)
			}
			data, err := current(c.path)
			if c.flags == 2 {
				if !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("file %s not deleted at receipt (%v)", c.path, err)
				}
			} else if err != nil {
				return err
			}
			if uint64(c.prefix)+uint64(len(c.newMid))+uint64(c.suffix) != uint64(len(data)) ||
				!bytes.Equal(data[c.prefix:uint32(len(data))-c.suffix], c.newMid) {
				return fmt.Errorf("new middle does not fit %s at receipt", c.path)
			}
			before := string(data[:c.prefix]) + string(c.oldMid) + string(data[uint32(len(data))-c.suffix:])
			got[c.path] = touchBefore{data: before, absent: c.flags == 1}
		}
		if _, err := w.Write([]byte{1}); err != nil {
			return err
		}
		if _, err := r.ReadByte(); err != io.EOF {
			return fmt.Errorf("expected exactly one Changes frame, read error %v", err)
		}
		return nil
	})
	return func(root string, relative map[string]touchBefore) {
		t.Helper()
		finish()
		want := make(map[string]touchBefore, len(relative))
		for p, before := range relative {
			want[filepath.Join(root, p)] = before
		}
		if !maps.Equal(got, want) {
			t.Fatalf("reconstructed files = %+v; want %+v", got, want)
		}
	}
}

func TestApplyTouchNotifications(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	split := strings.Repeat("x", 8191) + "é before"
	dir := folder(t, map[string]string{
		"both.txt": "base\n", "remove.txt": "gone\n", "same.txt": "old\n",
		"split.txt": split, "old-binary.txt": strings.Repeat("a", 9000) + "\x00", "new-binary.txt": "text",
	})
	f.newCheckout(dir, "c")
	f.put("c", "both.txt", "checkout\n")
	f.put("c", "new.txt", "new\n")
	f.put("c", "split.txt", strings.Repeat("x", 8191)+"ê after")
	f.put("c", "old-binary.txt", "now text")
	f.put("c", "new-binary.txt", "not text\xff")
	f.put("c", "same.txt", "same\n")
	f.remove("c", "remove.txt")
	write(t, filepath.Join(dir, "both.txt"), "folder\n")
	write(t, filepath.Join(dir, "same.txt"), "same\n")

	l := touchPeer(t)
	args := api.ApplyArgs{Checkout: "c", Touch: testTouchRoute(l), DryRun: true}
	ctx := context.Background()
	if _, err := f.reg.Apply(ctx, args); err != nil {
		t.Fatal(err)
	}
	noTouchConnection(t, l)
	args.DryRun, args.Atomic = false, true
	if r, err := f.reg.Apply(ctx, args); err != nil || !r.Refused {
		t.Fatalf("atomic apply = %+v, %v", r, err)
	}
	noTouchConnection(t, l)
	args.Atomic = false
	check := recordChanges(t, l, f, "c", false)
	r, err := f.reg.Apply(ctx, args)
	if err != nil || len(r.Conflicts) != 1 || !r.Conflicts[0].Markers {
		t.Fatalf("apply = %+v, %v", r, err)
	}
	check(r.Source, map[string]touchBefore{
		"both.txt": {data: "folder\n"}, "new.txt": {absent: true}, "remove.txt": {data: "gone\n"},
		"split.txt": {data: split},
	})
}

func TestApplyTouchPartialWrite(t *testing.T) {
	f := newFixture(t)
	dir := folder(t, map[string]string{"a.txt": "old", "z.txt": "old"})
	checkout := f.newCheckout(dir, "c").Checkout
	f.put("c", "a.txt", "new")
	f.put("c", "z.txt", "new")
	// The first rename succeeds, but a non-empty directory occupies the
	// second temporary destination, making its replacement fail.
	write(t, filepath.Join(dir, ".ovnfs-apply-z.txt", "entry"), "occupied")
	l := touchPeer(t)
	check := recordChanges(t, l, f, "c", false)
	if _, err := f.reg.Apply(t.Context(), api.ApplyArgs{Checkout: "c", Touch: testTouchRoute(l)}); err == nil {
		t.Fatal("expected second placement to fail")
	}
	check(checkout.Source, map[string]touchBefore{"a.txt": {data: "old"}})
}

func TestLandTouchNotifications(t *testing.T) {
	f := newLandFixture(t, "HEAD")
	tip := f.commit("one", map[string]string{"a.txt": "new\n", "new.txt": "added\n"})
	l := touchPeer(t)
	route := testTouchRoute(l)
	ctx := context.Background()
	if r, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "topic", Touch: route}); err != nil || r.Commit != tip {
		t.Fatalf("branch-only apply = %+v, %v", r, err)
	}
	noTouchConnection(t, l)
	args := api.LandArgs{Checkout: "work", Touch: route, DryRun: true}
	if _, err := f.reg.Land(ctx, args); err != nil {
		t.Fatal(err)
	}
	noTouchConnection(t, l)
	args.DryRun = false
	write(t, filepath.Join(f.dir, "a.txt"), "the user's\ntwo\nthree\n")
	if r, err := f.reg.Land(ctx, args); err != nil || !r.Refused {
		t.Fatalf("atomic land = %+v, %v", r, err)
	}
	noTouchConnection(t, l)
	write(t, filepath.Join(f.dir, "a.txt"), "one\ntwo\nthree\n")
	check := recordChanges(t, l, f.fixture, "work", false)
	r, err := f.reg.Land(ctx, args)
	if err != nil || r.Commit != tip || r.Refused {
		t.Fatalf("land = %+v, %v", r, err)
	}
	check(r.Source, map[string]touchBefore{
		"a.txt": {data: "one\ntwo\nthree\n"}, "new.txt": {absent: true},
	})
}

func TestPullFolderTouchSplices(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{
		"both.txt": "base\n", "binary.txt": strings.Repeat("x", 8192) + "\x00", "empty.txt": "", "gone.txt": "before\n",
		"new-binary.txt": "plain\n", "ill-formed.txt": "old\xff", "new-ill-formed.txt": "text",
		"splice.txt": "first\néabcZZ1last", "new-large.txt": "small",
		"large.txt": strings.Repeat("x", 4<<20+1), "same.txt": "before\n",
	})
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink("empty.txt", link); err != nil {
		t.Fatal(err)
	}
	f.newCheckout(dir, "c")
	f.put("c", "both.txt", "checkout\n")
	f.put("c", "same.txt", "same\n")
	for _, p := range []string{"gone.txt", "link.txt"} {
		if err := os.Remove(filepath.Join(dir, p)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"added.txt", "binary.txt", "both.txt", "empty.txt", "large.txt", "link.txt", "same.txt"} {
		write(t, filepath.Join(dir, p), "same\n")
	}
	write(t, filepath.Join(dir, "new-binary.txt"), strings.Repeat("x", 8192)+"\x00")
	write(t, filepath.Join(dir, "ill-formed.txt"), "text")
	write(t, filepath.Join(dir, "new-ill-formed.txt"), "new\xff")
	write(t, filepath.Join(dir, "new-large.txt"), strings.Repeat("x", (4<<20)+1))
	write(t, filepath.Join(dir, "splice.txt"), "first\nêbZZ123last")
	l := touchPeer(t)
	args := api.PullArgs{Checkout: "c", Touch: testTouchRoute(l), DryRun: true}
	ctx := context.Background()
	if _, err := f.reg.PullFolder(ctx, args); err != nil {
		t.Fatal(err)
	}
	noTouchConnection(t, l)
	args.DryRun = false
	check := recordChanges(t, l, f, "c", true)
	r, err := f.reg.PullFolder(ctx, args)
	if err != nil || len(r.Conflicts) != 1 || !r.Conflicts[0].Markers {
		t.Fatalf("pull = %+v, %v", r, err)
	}
	check(r.Source, map[string]touchBefore{
		"added.txt": {absent: true}, "both.txt": {data: "checkout\n"}, "empty.txt": {}, "gone.txt": {data: "before\n"},
		"splice.txt": {data: "first\néabcZZ1last"},
	})
	for _, p := range []string{"binary.txt", "large.txt", "link.txt"} {
		if got := f.read("c", p); got != "same\n" {
			t.Errorf("untrackable change kept %s from being pulled (result: %d bytes)", p, len(got))
		}
	}
}

func TestRemotePullTouchSplices(t *testing.T) {
	isolateGit(t)
	src, dst := newFixture(t), newFixture(t)
	dir := folder(t, map[string]string{"both.txt": "base\n", "direct.txt": "before\n", "empty.txt": ""})
	src.newCheckout(dir, "app")
	offer, remote := offerFixture(t, src, dst, "app")
	src.put("app", "both.txt", "local\n")
	dst.put(remote.Name, "both.txt", "remote\n")
	dst.put(remote.Name, "direct.txt", "after\n")
	dst.put(remote.Name, "added.txt", "new\n")
	dst.put(remote.Name, "empty.txt", "now filled\n")
	ctx := context.Background()
	pulled, err := dst.reg.RemoteChanges(ctx, remote.Name, offer.Tree)
	if err != nil {
		t.Fatal(err)
	}
	l := touchPeer(t)
	check := recordChanges(t, l, src, "app", true)
	r, err := src.reg.MergePull(ctx, api.PullArgs{Checkout: "app", Touch: testTouchRoute(l)}, offer.Tree, pulled)
	if err != nil || len(r.Conflicts) != 1 || !r.Conflicts[0].Markers {
		t.Fatalf("remote pull = %+v, %v", r, err)
	}
	check(filepath.Join(src.mount, "app"), map[string]touchBefore{
		"added.txt": {absent: true}, "both.txt": {data: "local\n"}, "direct.txt": {data: "before\n"}, "empty.txt": {},
	})
}

func TestPullFolderTouchFailedOverlay(t *testing.T) {
	f := newFixture(t)
	dir := folder(t, map[string]string{"a.txt": "first before", "z.txt": "second before"})
	f.newCheckout(dir, "c")
	f.put("c", "z.txt", "second before")
	h, err := f.reg.lookupCheckout("c")
	if err != nil {
		t.Fatal(err)
	}
	// The overlay still owns z.txt in memory. A directory obstructs its
	// spill when the incoming write exceeds the fixture's 1 MiB file limit.
	// O_TRUNC has already emptied the file, but none of the binary payload
	// reached it. This actual (empty text) postimage must still be reported.
	block := filepath.Join(h.fs.Upper(), "z.txt")
	if err := os.Mkdir(block, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(block)
	write(t, filepath.Join(dir, "a.txt"), "first after")
	write(t, filepath.Join(dir, "z.txt"), strings.Repeat("\x00", (1<<20)+1))
	l := touchPeer(t)
	check := recordChanges(t, l, f, "c", true)
	if _, err := f.reg.PullFolder(t.Context(), api.PullArgs{Checkout: "c", Touch: testTouchRoute(l)}); err == nil || !strings.Contains(err.Error(), "z.txt") {
		t.Fatalf("want placement error on z.txt, got %v", err)
	}
	check(filepath.Join(f.mount, "c"), map[string]touchBefore{"a.txt": {data: "first before"}, "z.txt": {data: "second before"}})
	if got := f.read("c", "z.txt"); got != "" {
		t.Fatalf("failed write left %d bytes; want empty regular file", len(got))
	}
}

func TestRemotePullTouchFailedSymlink(t *testing.T) {
	f := newFixture(t)
	dir := folder(t, map[string]string{"name": "before"})
	f.newCheckout(dir, "c")
	h, err := f.reg.lookupCheckout("c")
	if err != nil {
		t.Fatal(err)
	}
	// The name is unlinked before its incoming symlink is created. The
	// host refuses the NUL target, so the resulting change is a deletion.
	old, target := []byte("before"), []byte("invalid\x00target")
	base := store.File{Mode: store.ModeFile, ID: store.SHA256.HashBytes("blob", old)}
	link := store.File{Mode: store.ModeSymlink, ID: store.SHA256.HashBytes("blob", target)}
	pulled := peer.Pulled{
		Base: map[string]store.File{"name": base}, Files: map[string]store.File{"name": link},
		Data: map[store.OID][]byte{base.ID: old, link.ID: target},
	}
	l := touchPeer(t)
	check := recordChanges(t, l, f, "c", true)
	if _, err := f.reg.MergePull(t.Context(), api.PullArgs{Checkout: "c", Touch: testTouchRoute(l)}, h.base.view.Meta().Tree, pulled); err == nil || !strings.Contains(err.Error(), "name") {
		t.Fatalf("want symlink error on name, got %v", err)
	}
	check(filepath.Join(f.mount, "c"), map[string]touchBefore{"name": {data: "before"}})
}

func TestTouchBoundedBatch(t *testing.T) {
	old := leafBytes{store.File{Mode: store.ModeFile, ID: "old"}, bytes.Repeat([]byte("a"), 4<<20)}
	next := leafBytes{store.File{Mode: store.ModeFile, ID: "new"}, bytes.Repeat([]byte("b"), 4<<20)}
	// Both files are right at the inclusive text limit. Two full replacements
	// fit the batch but not one frame. Preserve raw paths and stop on rejection.
	first := filepath.Join(t.TempDir(), "\xff")
	for _, tc := range []struct {
		name string
		ack  byte
	}{
		{"accepted", 1},
		{"rejected", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := touchPeer(t)
			changes := newChangeLog(testTouchRoute(l), true)
			paths := []string{first, first + "2"}
			for _, name := range paths {
				changes.record(name, old, next)
			}
			finish := runTouchPeer(t, l, func(r *bufio.Reader, w io.Writer) error {
				for _, path := range paths {
					records, err := readChanges(r)
					if err != nil {
						return err
					}
					if len(records) != 1 || records[0].path != path || records[0].flags != 0 ||
						!bytes.Equal(records[0].oldMid, old.data) || !bytes.Equal(records[0].newMid, next.data) {
						return fmt.Errorf("incomplete or misordered edit for %q", path)
					}
					if _, err := w.Write([]byte{tc.ack}); err != nil {
						return err
					}
					if tc.ack == 0 {
						break
					}
				}
				if _, err := r.ReadByte(); err != io.EOF {
					return fmt.Errorf("expected end of batch, read error %v", err)
				}
				return nil
			})
			changes.flush(t.Context())
			finish()
		})
	}
}

func TestTouchPeerFailureDoesNotStopMerge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reject bool
		dial   bool
	}{
		{name: "no ACK"},
		{name: "rejected route", reject: true},
		{name: "no listener", dial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateGit(t)
			f := newFixture(t)
			dir := folder(t, map[string]string{"a.txt": "old\n", "b.txt": "old\n"})
			f.newCheckout(dir, "c")
			l := touchPeer(t)
			route := testTouchRoute(l)
			if tc.dial {
				if err := l.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				finish := runTouchPeer(t, l, func(r *bufio.Reader, w io.Writer) error {
					changes, err := readChanges(r)
					if err != nil {
						return err
					}
					if len(changes) != 2 || filepath.Base(changes[0].path) != "a.txt" || filepath.Base(changes[1].path) != "b.txt" {
						return fmt.Errorf("expected both writes in one frame, got %+v", changes)
					}
					if tc.reject {
						if _, err := w.Write([]byte{0}); err != nil {
							return err
						}
					}
					if more, err := io.ReadAll(r); err != nil || len(more) != 0 {
						return fmt.Errorf("peer should disconnect without more notifications: %q, %v", more, err)
					}
					return nil
				})
				defer finish()
			}
			f.put("c", "a.txt", "new\n")
			f.put("c", "b.txt", "new\n")
			if r, err := f.reg.Apply(context.Background(), api.ApplyArgs{Checkout: "c", Touch: route}); err != nil || len(r.Applied) != 2 {
				t.Fatalf("apply despite touch error = %+v, %v", r, err)
			}
			for _, name := range []string{"a.txt", "b.txt"} {
				if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "new\n" {
					t.Errorf("%s after apply = %q, %v", name, data, err)
				}
			}
		})
	}
}
