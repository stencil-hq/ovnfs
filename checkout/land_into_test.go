package checkout

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
)

// intoFixture is a landFixture whose checkout "work" has an uncommitted edit
// to b.txt when "part" is forked from it.
func newIntoFixture(t *testing.T) *landFixture {
	t.Helper()
	f := newLandFixture(t, "main")
	f.put("work", "b.txt", "work's b\n")
	if _, err := f.reg.Fork(context.Background(), api.ForkArgs{Checkout: "work", Name: "part"}); err != nil {
		t.Fatal(err)
	}
	return f
}

// git runs git against checkout name's private git directory.
func (f *landFixture) git(name string, args ...string) string {
	f.t.Helper()
	return gitRun(f.t, f.work, append([]string{"--git-dir", f.gitdir(name)}, args...)...)
}

// TestLandIntoCheckout lands a fork's commits on the branch of the checkout it
// was forked from: the branch and that checkout's files move together, the
// edit the fork inherited and committed is no conflict, an edit made there
// since stays on top, and the folder is left alone.
func TestLandIntoCheckout(t *testing.T) {
	f := newIntoFixture(t)
	ctx := context.Background()
	f.put("work", "a.txt", "one\ntwo\nthree, work's\n")
	want := f.commitIn("part", t.TempDir(), "part", map[string]string{"a.txt": "ONE\ntwo\nthree\n", "b.txt": "work's b\n", "new.txt": "new\n"})

	dry, err := f.reg.Land(ctx, api.LandArgs{Checkout: "part", Into: "work", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.git("work", "rev-parse", "HEAD"); got != f.old || f.read("work", "new.txt") != "<absent>" {
		t.Fatalf("a dry run moved work's HEAD to %s or wrote new.txt", got)
	}
	land, err := f.reg.Land(ctx, api.LandArgs{Checkout: "part", Into: "work"})
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]api.LandReply{"dry run": dry, "land": land} {
		if r.Source != filepath.Join(f.mount, "work") || r.Branch != "main" || r.Old != f.old || r.Commit != want || r.Refused ||
			!slices.Equal(changed(r.Applied), []string{"A new.txt"}) || !slices.Equal(r.Merged, []string{"a.txt"}) || len(r.Conflicts) != 0 {
			t.Errorf("%s = %+v", name, r)
		}
	}
	if got := f.git("work", "rev-parse", "refs/heads/main"); got != want {
		t.Errorf("work's main = %s, want %s", got, want)
	}
	if got := f.git("work", "diff", "--cached", "--name-only", "HEAD"); got != "" {
		t.Errorf("work's index differs from its HEAD in %q", got)
	}
	for p, want := range map[string]string{"a.txt": "ONE\ntwo\nthree, work's\n", "b.txt": "work's b\n", "new.txt": "new\n"} {
		if got := f.read("work", p); got != want {
			t.Errorf("work %s = %q, want %q", p, got, want)
		}
	}
	if got := gitRun(t, f.dir, "rev-parse", "HEAD"); got != f.old || gitRun(t, f.dir, "status", "--porcelain") != "" {
		t.Errorf("the folder moved to %s or changed", got)
	}
	again, err := f.reg.Land(ctx, api.LandArgs{Checkout: "part", Into: "work"})
	if err != nil || again.Old != want || again.Commit != want || len(again.Applied)+len(again.Merged) != 0 {
		t.Errorf("landing again = %+v, %v; want nothing to land", again, err)
	}
}

// TestLandIntoRefuses checks that whatever stands in the way stops a land into
// a checkout before it or its branch changes, and that --markers writes the
// conflict's markers there while the branch stays.
func TestLandIntoRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		into    string
		prepare func(f *landFixture)
		markers bool
		refused bool   // the reply is Refused with a conflict on a.txt
		message string // or the error says this
	}{
		{name: "overlapping edit", refused: true, prepare: func(f *landFixture) {
			f.put("work", "a.txt", "work's\ntwo\nthree\n")
		}},
		{name: "markers", markers: true, prepare: func(f *landFixture) {
			f.put("work", "a.txt", "work's\ntwo\nthree\n")
		}},
		{name: "branch moved", message: "land part --into work --rebase", prepare: func(f *landFixture) {
			f.commit("work's", map[string]string{"c.txt": "work's c\n"})
		}},
		{name: "staged", message: "staged changes in a.txt", prepare: func(f *landFixture) {
			f.git("work", "update-index", "--cacheinfo", "100644,"+f.git("work", "rev-parse", "HEAD:b.txt")+",a.txt")
		}},
		{name: "detached", message: "HEAD is detached in checkout work", prepare: func(f *landFixture) {
			f.git("work", "update-ref", "--no-deref", "HEAD", f.old)
		}},
		{name: "itself", into: "part", message: "cannot land into itself", prepare: func(*landFixture) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIntoFixture(t)
			f.commitIn("part", t.TempDir(), "part", map[string]string{"a.txt": "ONE\ntwo\nthree\n", "b.txt": "work's b\n"})
			tc.prepare(f)
			into := tc.into
			if into == "" {
				into = "work"
			}
			head, a := f.git("work", "rev-parse", "HEAD"), f.read("work", "a.txt")
			reply, err := f.reg.Land(context.Background(), api.LandArgs{Checkout: "part", Into: into, Markers: tc.markers})
			switch {
			case tc.refused:
				if err != nil || !reply.Refused || len(reply.Conflicts) != 1 || reply.Conflicts[0].Path != "a.txt" || reply.Commit != reply.Old {
					t.Fatalf("land = %+v, %v; want it refused over a.txt", reply, err)
				}
			case tc.markers:
				if err != nil || reply.Refused || len(reply.Conflicts) != 1 || !reply.Conflicts[0].Markers || reply.Commit != reply.Old {
					t.Fatalf("land = %+v, %v; want markers in a.txt", reply, err)
				}
				if got := f.read("work", "a.txt"); !hasMarkers([]byte(got)) {
					t.Fatalf("work a.txt = %q, want conflict markers", got)
				}
				a = f.read("work", "a.txt")
			default:
				if coded, ok := errors.AsType[*Error](err); !ok || !strings.Contains(coded.Message, tc.message) {
					t.Fatalf("land = %+v, %v; want an error saying %q", reply, err, tc.message)
				}
			}
			if got := f.git("work", "rev-parse", "HEAD"); got != head {
				t.Errorf("work's HEAD moved to %s", got)
			}
			if got := f.read("work", "a.txt"); got != a {
				t.Errorf("work a.txt = %q, was %q", got, a)
			}
		})
	}
}

// TestLandIntoRebase replays a fork's commits onto the branch of the checkout
// it came from once that branch has moved on, and refuses a checkout that
// never held that branch's commit rather than failing on the missing object.
func TestLandIntoRebase(t *testing.T) {
	f := newIntoFixture(t)
	ctx := context.Background()
	tip := f.commitIn("part", t.TempDir(), "part", map[string]string{"a.txt": "ONE\ntwo\nthree\n", "b.txt": "work's b\n"})
	moved := f.commit("work's", map[string]string{"c.txt": "work's c\n"})
	reply, err := f.reg.Land(ctx, api.LandArgs{Checkout: "part", Into: "work", Rebase: true})
	if err != nil || reply.ReplayedFrom != tip || reply.Old != moved || len(reply.Conflicts) != 0 || !slices.Equal(changed(reply.Applied), []string{"M a.txt"}) {
		t.Fatalf("replay = %+v, %v", reply, err)
	}
	if got := f.git("work", "rev-parse", "HEAD^"); got != moved || f.git("work", "rev-parse", "HEAD") != reply.Commit {
		t.Errorf("work's HEAD = %s on %s, want %s on %s", f.git("work", "rev-parse", "HEAD"), got, reply.Commit, moved)
	}
	if got := f.read("work", "a.txt"); got != "ONE\ntwo\nthree\n" {
		t.Errorf("work a.txt = %q", got)
	}
	if got := f.git("part", "rev-parse", "HEAD"); got != tip {
		t.Errorf("part was rewritten to %s", got)
	}

	// A checkout opened on the folder never held work's commits.
	if _, err := f.reg.New(ctx, api.NewArgs{Dir: f.dir, Name: "other", Rev: "HEAD"}); err != nil {
		t.Fatal(err)
	}
	f.commitIn("other", t.TempDir(), "other", map[string]string{"b.txt": "other's b\n"})
	if _, err := f.reg.Land(ctx, api.LandArgs{Checkout: "other", Into: "work"}); err == nil || !strings.Contains(err.Error(), "holds commits the checkout's are not based on") {
		t.Errorf("land other into work: %v; want it refused as not based on work's branch", err)
	}
}

// TestLandIntoEachOther lands two checkouts into each other at once: the
// merge locks are taken in one order, so neither waits forever.
func TestLandIntoEachOther(t *testing.T) {
	f := newIntoFixture(t)
	f.commitIn("part", t.TempDir(), "part", map[string]string{"a.txt": "ONE\ntwo\nthree\n", "b.txt": "work's b\n"})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for range 10 {
			for _, pair := range [][2]string{{"part", "work"}, {"work", "part"}} {
				wg.Go(func() {
					_, _ = f.reg.Land(context.Background(), api.LandArgs{Checkout: pair[0], Into: pair[1], DryRun: true})
				})
			}
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("lands into each other did not finish")
	}
}
