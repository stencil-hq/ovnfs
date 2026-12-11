package checkout

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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
	f := newLandFixture(t, "")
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
// a checkout before it or its branch changes, --markers included.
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
		{name: "markers", markers: true, message: "--markers cannot be combined with --into", prepare: func(f *landFixture) {
			f.put("work", "a.txt", "work's\ntwo\nthree\n")
		}},
		{name: "pulled from the folder", message: "uncommitted changes in a.txt on top of the commits", prepare: func(f *landFixture) {
			write(f.t, filepath.Join(f.dir, "a.txt"), "one\ntwo\nthree, the folder's\n")
			if _, err := f.reg.PullFolder(context.Background(), api.PullArgs{Checkout: "part"}); err != nil {
				f.t.Fatal(err)
			}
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

// TestLandIntoLeavesInheritedWork lands a fork that committed part of the work
// in progress it inherited, staged line by line, and left the rest: what it
// started with is not its own to commit, so the land needs no --skip-dirty,
// and only the commit reaches the checkout it came from, whether that still
// holds the work, set it aside, or committed more since (with --rebase).
func TestLandIntoLeavesInheritedWork(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(f *landFixture)
		rebase  bool
		a       string // work's a.txt after the land
	}{
		{name: "work keeps it", a: "ONE\ntwo\nthree, in progress\n", prepare: func(*landFixture) {}},
		{name: "work set it aside", a: "ONE\ntwo\nthree\n", prepare: func(f *landFixture) {
			f.put("work", "a.txt", "one\ntwo\nthree\n")
		}},
		{name: "work committed since", rebase: true, a: "ONE\ntwo\nthree, in progress\n", prepare: func(f *landFixture) {
			f.commit("work's", map[string]string{"c.txt": "work's c\n"})
		}},
		{name: "the fork's snapshot dropped", a: "ONE\ntwo\nthree, in progress\n", prepare: func(f *landFixture) {
			for _, c := range f.ls().Checkouts {
				if c.Name == "part" {
					f.reg.mu.RLock()
					s := f.reg.snapshots[c.Parent]
					f.reg.mu.RUnlock()
					if _, err := f.reg.waitHashed(context.Background(), s); err != nil {
						f.t.Fatal(err)
					}
					if err := f.reg.Drop(context.Background(), api.DropArgs{Snapshot: c.Parent}); err != nil {
						f.t.Fatal(err)
					}
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLandFixture(t, "main")
			f.put("work", "a.txt", "ONE\ntwo\nthree, in progress\n")
			f.put("work", "wip.txt", "in progress\n")
			if _, err := f.reg.Fork(context.Background(), api.ForkArgs{Checkout: "work", Name: "part"}); err != nil {
				t.Fatal(err)
			}
			tip := f.commitIn("part", t.TempDir(), "line one", map[string]string{"a.txt": "ONE\ntwo\nthree\n"})
			f.put("part", "a.txt", "ONE\ntwo\nthree, in progress\n")
			tc.prepare(f)
			reply, err := f.reg.Land(context.Background(), api.LandArgs{Checkout: "part", Into: "work", Rebase: tc.rebase})
			if err != nil || reply.Left != 0 || len(reply.Conflicts) != 0 || tc.rebase != (reply.ReplayedFrom == tip) {
				t.Fatalf("land = %+v, %v; want part's commit landed", reply, err)
			}
			if got := f.git("work", "show", "HEAD:a.txt"); got != "ONE\ntwo\nthree" {
				t.Errorf("work's HEAD a.txt = %q", got)
			}
			if got := f.read("work", "a.txt"); got != tc.a {
				t.Errorf("work a.txt = %q, want %q", got, tc.a)
			}
			if got := f.read("work", "wip.txt"); got != "in progress\n" {
				t.Errorf("work wip.txt = %q", got)
			}
		})
	}
}

// TestLandIntoCRLFCheckout lands into a checkout git checks text out of with
// CRLF line endings: the base merges in that form, so edits of different lines
// on both sides merge, and the part of an inherited edit the fork committed
// lands as git checks it out, not as its blob, also when replayed with
// --rebase. Files work holds with LF line endings merge and land so, whatever
// line endings part's files have.
func TestLandIntoCRLFCheckout(t *testing.T) {
	const crlf = "*.txt text eol=crlf\n"
	autocrlf := []string{"core.autocrlf", "true"}
	for _, tc := range []struct {
		name       string
		attributes string   // the folder's .gitattributes
		config     []string // the folder repository's git config
		nl         string   // the line ending of the checkouts' files
		partNL     string   // the line ending of the a.txt part commits, when not nl
		partAttrs  string   // a .gitattributes part commits
		rebase     bool     // work commits since part forked, so part's commits replay
		lf         bool     // git checks text out with LF line endings
	}{
		{name: "eol attribute", attributes: crlf, nl: "\r\n"},
		{name: "core.autocrlf", config: autocrlf, nl: "\r\n"},
		{name: "core.autocrlf, rebased", config: autocrlf, nl: "\r\n", rebase: true},
		{name: "LF files under core.autocrlf", config: autocrlf, nl: "\n"},
		{name: "LF files under an eol attribute, rebased", attributes: crlf, nl: "\n", rebase: true},
		{name: "part's LF file into CRLF files", config: autocrlf, nl: "\r\n", partNL: "\n"},
		{name: "part's CRLF file into LF files", config: autocrlf, nl: "\n", partNL: "\r\n"},
		{name: "part's CRLF file under core.autocrlf=input", config: []string{"core.autocrlf", "input"}, nl: "\n", partNL: "\r\n", lf: true},
		{name: "an eol attribute part commits", nl: "\n", partAttrs: crlf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateGit(t)
			lines := func(s string) string { return strings.ReplaceAll(s, "\n", tc.nl) }
			partLines := lines
			if tc.partNL != "" {
				partLines = func(s string) string { return strings.ReplaceAll(s, "\n", tc.partNL) }
			}
			f := &landFixture{fixture: newFixture(t), work: t.TempDir()}
			// a.txt and b.txt as git checks them out, or as a tool wrote them.
			f.dir = folder(t, map[string]string{".gitattributes": tc.attributes, "a.txt": lines("one\ntwo\nthree\n"), "b.txt": lines("b\n")})
			gitRun(t, f.dir, "init", "-q", "-b", "main")
			if tc.config != nil {
				gitRun(t, f.dir, append([]string{"config"}, tc.config...)...)
			}
			gitRun(t, f.dir, "add", "--all")
			gitRun(t, f.dir, "commit", "-qm", "initial")
			if _, err := f.reg.New(context.Background(), api.NewArgs{Dir: f.dir, Name: "work"}); err != nil {
				t.Fatal(err)
			}
			f.put("work", "b.txt", lines("B\nmore\n")) // part's to inherit
			if _, err := f.reg.Fork(context.Background(), api.ForkArgs{Checkout: "work", Name: "part"}); err != nil {
				t.Fatal(err)
			}
			worktree := func() string {
				dir := t.TempDir()
				write(t, filepath.Join(dir, ".gitattributes"), tc.attributes)
				return dir
			}
			if tc.rebase {
				f.commitIn("work", worktree(), "work's", map[string]string{"c.txt": lines("work's c\n")})
			}
			f.put("work", "a.txt", lines("one\ntwo\nthree, work's\n"))
			f.put("work", "b.txt", lines("b\n")) // set aside
			committing := map[string]string{"a.txt": partLines("ONE\ntwo\nthree\n"), "b.txt": lines("B\n"), "new.txt": partLines("new\n")}
			if tc.partAttrs != "" {
				committing[".gitattributes"] = tc.partAttrs
			}
			want := f.commitIn("part", worktree(), "part", committing)
			f.put("part", "b.txt", lines("B\nmore\n")) // the rest left out, as git add -p does
			if blob := f.git("part", "cat-file", "blob", "HEAD:a.txt"); strings.Contains(blob, "\r") {
				t.Fatalf("part committed a.txt as %q; want LF line endings", blob)
			}

			// A dry run reads the commits before work's repository has them.
			dry, err := f.reg.Land(context.Background(), api.LandArgs{Checkout: "part", Into: "work", Rebase: tc.rebase, DryRun: true})
			if err != nil || dry.Refused || len(dry.Merged) != 1 || f.read("work", "new.txt") != "<absent>" {
				t.Fatalf("dry run = %+v, %v; want a.txt to merge and nothing written", dry, err)
			}
			reply, err := f.reg.Land(context.Background(), api.LandArgs{Checkout: "part", Into: "work", Rebase: tc.rebase})
			if err != nil || reply.Refused || tc.rebase != (reply.ReplayedFrom == want) {
				t.Fatalf("land = %+v, %v; want the edits merged", reply, err)
			}
			if got := f.git("work", "rev-parse", "HEAD"); !tc.rebase && got != want {
				t.Errorf("work's HEAD = %s; want part's commit %s", got, want)
			}
			// A file new to work takes the form git checks it out in.
			newFile := "new\r\n"
			if tc.lf {
				newFile = "new\n"
			}
			for p, data := range map[string]string{"a.txt": lines("ONE\ntwo\nthree, work's\n"), "b.txt": lines("B\n"), "new.txt": newFile} {
				if got := f.read("work", p); got != data {
					t.Errorf("work's %s = %q; want %q", p, got, data)
				}
			}
		})
	}
}

// TestLandIntoInheritedLFSFile lands a fork that committed, as git-lfs stores
// it, a file it holds as it inherited it. When the pointer names that file,
// the file stays and the pointer text never reaches the target; a pointer
// naming another object is refused; a file git-lfs does not store is text.
func TestLandIntoInheritedLFSFile(t *testing.T) {
	object := "a large file, in progress\n"
	sum := sha256.Sum256([]byte(object))
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%x\nsize %d\n", sum, len(object))
	for _, tc := range []struct {
		name    string
		lfs     bool   // git-lfs is configured to check out b.txt, which has filter=lfs
		pointer string // what part commits as b.txt
		refused string // the land fails saying this; "" lands it, nothing written for lfs
	}{
		{name: "pointer to the file", lfs: true, pointer: pointer},
		{name: "pointer to another file", lfs: true, pointer: strings.Replace(pointer, "size ", "size 1", 1), refused: "it is a Git LFS file"},
		{name: "git-lfs not configured", pointer: strings.Replace(pointer, "size ", "size 1", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLandFixture(t, "main")
			f.commit("lfs", map[string]string{".gitattributes": "b.txt filter=lfs\n"})
			f.put("work", "b.txt", object)
			if _, err := f.reg.Fork(context.Background(), api.ForkArgs{Checkout: "work", Name: "part"}); err != nil {
				t.Fatal(err)
			}
			f.commitIn("part", t.TempDir(), "large file", map[string]string{"b.txt": tc.pointer})
			f.put("part", "b.txt", object)
			if tc.lfs {
				// After the commit: git-lfs itself is not needed to land. Only
				// part's configuration names the filter, and work's would
				// convert line endings without it.
				f.git("part", "config", "filter.lfs.process", "git-lfs filter-process")
				f.git("work", "config", "core.autocrlf", "true")
			}
			reply, err := f.reg.Land(context.Background(), api.LandArgs{Checkout: "part", Into: "work"})
			switch {
			case tc.refused != "":
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("land = %+v, %v; want it refused saying %q", reply, err, tc.refused)
				}
			case tc.lfs:
				if err != nil || len(reply.Conflicts)+len(reply.Applied)+len(reply.Merged) != 0 {
					t.Fatalf("land = %+v, %v; want the pointer landed with nothing written", reply, err)
				}
			case err != nil || !reply.Refused || len(reply.Conflicts) != 1 || reply.Conflicts[0].Path != "b.txt":
				t.Fatalf("land = %+v, %v; want the pointer text merged as text, conflicting over b.txt", reply, err)
			}
			if got := f.read("work", "b.txt"); got != object {
				t.Errorf("work b.txt = %q, want the object", got)
			}
		})
	}
}

// TestLandIntoOtherRepository refuses a checkout of another repository, whose
// history a replay would otherwise graft onto the target's branch.
func TestLandIntoOtherRepository(t *testing.T) {
	f := newIntoFixture(t)
	dir := folder(t, map[string]string{"x.txt": "x\n"})
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", "--all")
	gitRun(t, dir, "commit", "-qm", "other")
	if _, err := f.reg.New(context.Background(), api.NewArgs{Dir: dir, Name: "alien", Rev: "main"}); err != nil {
		t.Fatal(err)
	}
	f.commitIn("alien", t.TempDir(), "alien", map[string]string{"x.txt": "X\n"})
	head := f.git("work", "rev-parse", "HEAD")
	_, err := f.reg.Land(context.Background(), api.LandArgs{Checkout: "alien", Into: "work", Rebase: true})
	if err == nil || !strings.Contains(err.Error(), "different repositories") {
		t.Fatalf("land alien into work: %v; want it refused", err)
	}
	if got := f.git("work", "rev-parse", "HEAD"); got != head || f.read("work", "x.txt") != "<absent>" {
		t.Errorf("work moved to %s or took x.txt", got)
	}
}

// TestLandIntoSubmoduleCommit lands a commit that moves a submodule: its
// commit has no file to merge, so the branch moves with nothing written.
func TestLandIntoSubmoduleCommit(t *testing.T) {
	app := submoduleRepo(t)
	f := &landFixture{fixture: newFixture(t), work: t.TempDir(), dir: app}
	f.old = gitRun(t, app, "rev-parse", "HEAD")
	ctx := context.Background()
	if _, err := f.reg.New(ctx, api.NewArgs{Dir: app, Name: "work", Rev: "main"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.Fork(ctx, api.ForkArgs{Checkout: "work", Name: "part"}); err != nil {
		t.Fatal(err)
	}
	f.git("part", "update-index", "--cacheinfo", "160000,"+f.old+",vendor/sub")
	gitRun(t, f.work, "--git-dir", f.gitdir("part"), "--work-tree", f.work, "commit", "-qm", "bump")
	want := f.git("part", "rev-parse", "HEAD")
	reply, err := f.reg.Land(ctx, api.LandArgs{Checkout: "part", Into: "work"})
	if err != nil || reply.Commit != want || len(reply.Conflicts)+len(reply.Applied)+len(reply.Merged) != 0 {
		t.Fatalf("land = %+v, %v; want the bump landed with no file merged", reply, err)
	}
	if got := f.git("work", "rev-parse", "HEAD:vendor/sub"); got != f.old {
		t.Errorf("work's vendor/sub = %s, want %s", got, f.old)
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
