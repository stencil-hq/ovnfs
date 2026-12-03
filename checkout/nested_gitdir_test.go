package checkout

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/api"
)

// nestedRepos returns app, a repository to open checkouts of, and main, one beside
// it for the work trees nested in app to link to.
func nestedRepos(t *testing.T) (app, main string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGit(t)
	work := t.TempDir()
	app, main = filepath.Join(work, "app"), filepath.Join(work, "main")
	for _, dir := range []string{app, main} {
		gitRun(t, work, "init", "-q", "-b", "main", dir)
		write(t, filepath.Join(dir, "a.txt"), "a\n")
		gitRun(t, dir, "add", "a.txt")
		gitRun(t, dir, "commit", "-q", "-m", "init")
	}
	return app, main
}

// assertPrivate checks that git, run in directory p of an exported checkout, works
// there with a git directory of the checkout's own, and returns p's host directory.
func (f *fixture) assertPrivate(checkout, exported, p string) string {
	f.t.Helper()
	dir := filepath.Join(exported, filepath.FromSlash(p))
	own := realDir(f.t, f.gitdir(checkout)) + string(filepath.Separator)
	for _, arg := range []string{"--absolute-git-dir", "--git-common-dir"} {
		got := filepath.FromSlash(gitRun(f.t, dir, "rev-parse", "--path-format=absolute", arg))
		if len(got) <= len(own) || got[:len(own)] != own {
			f.t.Fatalf("%s: git rev-parse %s = %s, want it below %s", p, arg, got, own)
		}
	}
	if got, want := filepath.FromSlash(gitRun(f.t, dir, "rev-parse", "--show-toplevel")), realDir(f.t, dir); got != want {
		f.t.Fatalf("%s: work tree %s, want %s", p, got, want)
	}
	return dir
}

// TestNestedWorktreeIntentToAdd keeps an intent-to-add entry a checkout makes in a
// nested linked work tree out of the folder's index and every other checkout's.
func TestNestedWorktreeIntentToAdd(t *testing.T) {
	f := newFixture(t)
	app, main := nestedRepos(t)
	dep := filepath.Join(app, "dep")
	gitRun(t, main, "worktree", "add", "-q", "-b", "topic", dep)
	f.newCheckout(app, "a")
	f.newCheckout(app, "b")
	a, b := filepath.Join(f.export("a"), "dep"), filepath.Join(f.export("b"), "dep")
	write(t, filepath.Join(a, "new.txt"), "new\n")
	gitRun(t, a, "add", "-N", "new.txt")
	for name, dir := range map[string]string{"folder": dep, "other checkout": b} {
		if got := gitRun(t, dir, "status", "--porcelain"); got != "" {
			t.Errorf("%s status = %q, want clean", name, got)
		}
	}
	if got := gitRun(t, a, "status", "--porcelain"); got != "A new.txt" && got != " A new.txt" {
		t.Errorf("checkout status = %q, want its own entry", got)
	}
	f.assertPrivate("a", filepath.Dir(a), "dep")
	if _, err := os.Stat(filepath.Join(dep, "new.txt")); err == nil {
		t.Error("the checkout's file reached the folder")
	}
}

// nestedWorktree is nestedRepos with a work tree of main linked into app as dep, on
// branch topic.
func nestedWorktree(t *testing.T) (app, main, dep string) {
	t.Helper()
	app, main = nestedRepos(t)
	dep = filepath.Join(app, "dep")
	gitRun(t, main, "worktree", "add", "-q", "-b", "topic", dep)
	return app, main, dep
}

// TestNestedWorktreeCommit keeps a checkout's commit in a nested linked work tree
// off the branch the folder has checked out there.
func TestNestedWorktreeCommit(t *testing.T) {
	f := newFixture(t)
	app, main, dep := nestedWorktree(t)
	head := gitRun(t, dep, "rev-parse", "HEAD")
	f.newCheckout(app, "a")
	a := filepath.Join(f.export("a"), "dep")
	write(t, filepath.Join(a, "new.txt"), "new\n")
	gitRun(t, a, "add", "new.txt")
	gitRun(t, a, "commit", "-q", "-m", "agent")
	if got := gitRun(t, a, "rev-parse", "HEAD"); got == head {
		t.Error("the checkout's commit did not move its own HEAD")
	}
	if got := gitRun(t, a, "symbolic-ref", "HEAD"); got != "refs/heads/topic" {
		t.Errorf("checkout on %s, want the folder's branch", got)
	}
	if got := gitRun(t, main, "rev-parse", "topic"); got != head {
		t.Errorf("folder's branch moved to %s", got)
	}
	if got := gitRun(t, dep, "status", "--porcelain"); got != "" {
		t.Errorf("folder status = %q, want clean", got)
	}
}

// TestNestedWorktreeRefs keeps the branches, tags and stashes a checkout makes in a
// nested linked work tree out of the repository the work tree belongs to.
func TestNestedWorktreeRefs(t *testing.T) {
	f := newFixture(t)
	app, main, _ := nestedWorktree(t)
	refs := gitRun(t, main, "for-each-ref")
	f.newCheckout(app, "a")
	a := filepath.Join(f.export("a"), "dep")
	gitRun(t, a, "branch", "agent")
	gitRun(t, a, "tag", "agent")
	write(t, filepath.Join(a, "a.txt"), "edited\n")
	gitRun(t, a, "stash", "-q")
	if got := gitRun(t, main, "for-each-ref"); got != refs {
		t.Errorf("refs of the repository = %q, want %q", got, refs)
	}
}

// TestNestedWorktreeIndex starts a checkout's nested linked work tree from the
// folder's index and branches.
func TestNestedWorktreeIndex(t *testing.T) {
	f := newFixture(t)
	app, _, dep := nestedWorktree(t)
	write(t, filepath.Join(dep, "staged.txt"), "staged\n")
	gitRun(t, dep, "add", "staged.txt")
	f.newCheckout(app, "a")
	a := f.assertPrivate("a", f.export("a"), "dep")
	if got := gitRun(t, a, "diff", "--cached", "--name-only"); got != "staged.txt" {
		t.Errorf("staged = %q, want what the folder had staged", got)
	}
	if got, want := gitRun(t, a, "for-each-ref"), gitRun(t, dep, "for-each-ref"); got != want {
		t.Errorf("refs = %q, want %q", got, want)
	}
}

// TestNestedWorktreeSiblings gives work trees of one repository, at paths that
// could be mistaken for one another, a git directory each.
func TestNestedWorktreeSiblings(t *testing.T) {
	f := newFixture(t)
	app, main := nestedRepos(t)
	paths := []string{"x/dep", "x%2Fdep", "x-dep", "x/dep2"}
	for i, p := range paths {
		gitRun(t, main, "worktree", "add", "-q", "-b", "topic"+string(rune('0'+i)), filepath.Join(app, filepath.FromSlash(p)))
	}
	f.newCheckout(app, "a")
	exported := f.export("a")
	seen := map[string]string{}
	for i, p := range paths {
		dir := f.assertPrivate("a", exported, p)
		gitdir := gitRun(t, dir, "rev-parse", "--absolute-git-dir")
		if other, ok := seen[gitdir]; ok {
			t.Errorf("%s and %s share %s", p, other, gitdir)
		}
		seen[gitdir] = p
		if got, want := gitRun(t, dir, "branch", "--show-current"), "topic"+string(rune('0'+i)); got != want {
			t.Errorf("%s on branch %s, want %s", p, got, want)
		}
	}
}

// TestNestedWorktreeFork gives forks and checkouts of snapshots a private git
// directory of their own for a nested linked work tree, holding the commits made
// in the checkout they come from, also once the daemon restarted.
func TestNestedWorktreeFork(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	app, _, dep := nestedWorktree(t)
	head := gitRun(t, dep, "rev-parse", "HEAD")
	f.newCheckout(app, "a")
	a := f.assertPrivate("a", f.export("a"), "dep")
	gitRun(t, a, "commit", "-q", "--allow-empty", "-m", "agent")
	agent := gitRun(t, a, "rev-parse", "HEAD")
	if _, err := f.reg.Fork(ctx, api.ForkArgs{Checkout: "a", Name: "child"}); err != nil {
		t.Fatal(err)
	}
	snap, err := f.reg.Snap(ctx, api.SnapArgs{Checkout: "a", Wait: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if _, err := f.reg.New(ctx, api.NewArgs{Snapshot: snap.Snapshot.ID, Name: "later"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"child", "later", "a"} {
		dir := f.assertPrivate(name, f.export(name), "dep")
		if got := gitRun(t, dir, "rev-parse", "HEAD"); got != agent {
			t.Errorf("%s at %s, want %s", name, got, agent)
		}
		if got := gitRun(t, dir, "config", "--get", "ovnfs.checkout"); got != name {
			t.Errorf("%s: marker = %q", name, got)
		}
		gitRun(t, dir, "commit", "-q", "--allow-empty", "-m", name)
	}
	for _, name := range []string{"a", "child", "later"} {
		if err := f.reg.Rm(ctx, api.RmArgs{Checkout: name}); err != nil {
			t.Fatal(err)
		}
	}
	if got := gitRun(t, dep, "rev-parse", "HEAD"); got != head {
		t.Errorf("folder moved to %s", got)
	}
	gitRun(t, dep, "fsck", "--connectivity-only")
}

// TestNestedWorktreeFollowsFolder opens each checkout on the HEAD and index a
// nested linked work tree has then, though a commit there changes no file below
// the folder.
func TestNestedWorktreeFollowsFolder(t *testing.T) {
	f := newFixture(t)
	app, _, dep := nestedWorktree(t)
	for _, name := range []string{"a", "b", "c"} {
		f.newCheckout(app, name)
		got := gitRun(t, filepath.Join(f.export(name), "dep"), "rev-parse", "HEAD")
		if want := gitRun(t, dep, "rev-parse", "HEAD"); got != want {
			t.Errorf("checkout %s at %s, want the folder's %s", name, got, want)
		}
		gitRun(t, dep, "commit", "-q", "--allow-empty", "-m", "folder "+name)
	}
}

// TestNestedSeparateGitdir gives a nested repository whose git directory lies
// elsewhere (git init --separate-git-dir) a private one.
func TestNestedSeparateGitdir(t *testing.T) {
	f := newFixture(t)
	app, main := nestedRepos(t)
	dep, gitdir := filepath.Join(app, "dep"), filepath.Join(filepath.Dir(main), "dep.git")
	gitRun(t, app, "clone", "-q", "--separate-git-dir", gitdir, main, dep)
	// Git records it here itself when it moves a git directory.
	gitRun(t, dep, "config", "core.worktree", dep)
	head := gitRun(t, dep, "rev-parse", "HEAD")
	f.newCheckout(app, "a")
	a := f.assertPrivate("a", f.export("a"), "dep")
	gitRun(t, a, "commit", "-q", "--allow-empty", "-m", "agent")
	if got := gitRun(t, dep, "rev-parse", "HEAD"); got != head {
		t.Errorf("folder moved to %s", got)
	}
}

// TestNestedGitdirSymlink gives a nested repository whose .git is a symlink a
// private git directory.
func TestNestedGitdirSymlink(t *testing.T) {
	f := newFixture(t)
	app, main := nestedRepos(t)
	dep := filepath.Join(app, "dep")
	gitRun(t, app, "clone", "-q", main, dep)
	moved := filepath.Join(filepath.Dir(main), "moved.git")
	if err := os.Rename(filepath.Join(dep, ".git"), moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, filepath.Join(dep, ".git")); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	f.newCheckout(app, "a")
	f.assertPrivate("a", f.export("a"), "dep")
}

// TestNestedWorktreeInNestedRepository gives a linked work tree a private git
// directory wherever it lies: in a nested repository whose own .git stays a local
// copy, and in the repository it belongs to, by an absolute or a relative gitfile.
func TestNestedWorktreeInNestedRepository(t *testing.T) {
	f := newFixture(t)
	app, main := nestedRepos(t)
	gitRun(t, app, "clone", "-q", main, filepath.Join(app, "own"))
	gitRun(t, main, "worktree", "add", "-q", "-b", "topic", filepath.Join(app, "own", "dep"))
	gitRun(t, app, "worktree", "add", "-q", "-b", "self", filepath.Join(app, "self"))
	gitRun(t, app, "worktree", "add", "-q", "-b", "near", filepath.Join(app, "near"))
	write(t, filepath.Join(app, "near", ".git"), "gitdir: ../.git/worktrees/near\n")
	f.newCheckout(app, "a")
	exported := f.export("a")
	for _, p := range []string{"own/dep", "self", "near"} {
		f.assertPrivate("a", exported, p)
	}
}

// TestNestedWorktreeSubmodule keeps a submodule of a nested linked work tree, whose
// git directory is the work tree's, private too.
func TestNestedWorktreeSubmodule(t *testing.T) {
	f := newFixture(t)
	app, main, dep := nestedWorktree(t)
	gitRun(t, dep, "-c", "protocol.file.allow=always", "submodule", "add", "-q", main, "vendor/sub")
	gitRun(t, dep, "commit", "-q", "-m", "add submodule")
	f.newCheckout(app, "a")
	exported := f.export("a")
	f.assertPrivate("a", exported, "dep")
	f.assertPrivate("a", exported, "dep/vendor/sub")
	if got := gitRun(t, filepath.Join(exported, "dep"), "status", "--porcelain"); got != "" {
		t.Errorf("git status in the checkout = %q", got)
	}
}

// TestNestedSubmoduleOfLocalRepository leaves a submodule of a nested
// repository whose .git is a local copy to that copy, which its relative gitfile
// names.
func TestNestedSubmoduleOfLocalRepository(t *testing.T) {
	f := newFixture(t)
	app, main := nestedRepos(t)
	own := filepath.Join(app, "own")
	gitRun(t, app, "clone", "-q", main, own)
	gitRun(t, own, "-c", "protocol.file.allow=always", "submodule", "add", "-q", main, "sub")
	gitRun(t, own, "commit", "-q", "-m", "add submodule")
	f.newCheckout(app, "a")
	exported := f.export("a")
	want := realDir(t, filepath.Join(exported, "own", ".git", "modules", "sub"))
	if got := filepath.FromSlash(gitRun(t, filepath.Join(exported, "own", "sub"), "rev-parse", "--absolute-git-dir")); got != want {
		t.Errorf("git directory %s, want %s", got, want)
	}
}

// TestNestedGitfileUnreadable shows no .git in a checkout where a nested gitfile
// leads to a repository the capture cannot read, so git run there cannot write it.
func TestNestedGitfileUnreadable(t *testing.T) {
	f := newFixture(t)
	app, main, dep := nestedWorktree(t)
	// An extension this build does not know, as a newer git may write.
	gitRun(t, main, "config", "core.repositoryformatversion", "1")
	gitRun(t, main, "config", "extensions.unknown", "true")
	reply := f.newCheckout(app, "a")
	if got := f.read("a", "dep/.git"); got != "<absent>" {
		t.Errorf("dep/.git = %q, want none", got)
	}
	if got := f.read("a", "dep/a.txt"); got != "a\n" {
		t.Errorf("dep/a.txt = %q", got)
	}
	if !strings.Contains(strings.Join(reply.Warnings, "\n"), "dep") {
		t.Errorf("warnings = %q, want one naming %s", reply.Warnings, dep)
	}
}

// TestNestedSeparateGitdirWorktreeConfig works in the checkout, not the folder, when
// the folder's work tree is recorded in config.worktree, where git sparse-checkout
// moves core.worktree.
func TestNestedSeparateGitdirWorktreeConfig(t *testing.T) {
	f := newFixture(t)
	app, main := nestedRepos(t)
	dep, gitdir := filepath.Join(app, "dep"), filepath.Join(filepath.Dir(main), "dep.git")
	gitRun(t, app, "clone", "-q", "--separate-git-dir", gitdir, main, dep)
	gitRun(t, dep, "config", "extensions.worktreeConfig", "true")
	gitRun(t, dep, "config", "--worktree", "core.worktree", dep)
	gitRun(t, dep, "config", "--worktree", "core.sparseCheckout", "false")
	f.newCheckout(app, "a")
	a := f.assertPrivate("a", f.export("a"), "dep")
	if got := gitRun(t, a, "config", "--worktree", "core.sparseCheckout"); got != "false" {
		t.Errorf("core.sparseCheckout = %q, want the folder's", got)
	}
}

// TestNestedWorktreeHooks runs a nested linked work tree's hooks in the checkout
// when the folder's hooks are linked, and not otherwise.
func TestNestedWorktreeHooks(t *testing.T) {
	f := newHooksFixture(t)
	app, main, _ := nestedWorktree(t)
	record := installHook(t, filepath.Join(main, ".git", "hooks"))
	f.newCheckout(app, "a")
	f.assertPrivate("a", f.export("a"), "dep")
	f.assertHookCheckout("a", "dep", record)
	if _, err := f.reg.Fork(context.Background(), api.ForkArgs{Checkout: "a", Name: "child"}); err != nil {
		t.Fatal(err)
	}
	f.assertPrivate("child", f.export("child"), "dep")
	f.assertHookCheckout("child", "dep", record)
}

// TestNestedWorktreeRevision keeps a nested linked work tree's repository out of a
// checkout opened on a revision, of the folder or of another checkout: whatever such
// a checkout shows there, its git is not the folder's.
func TestNestedWorktreeRevision(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	app, main, _ := nestedWorktree(t)
	parent := f.newCheckout(app, "a").Checkout
	for name, dir := range map[string]string{"folder": app, "checkout": parent.Path} {
		f.export("a") // where the revision of a checkout is asked for
		if _, err := f.reg.New(ctx, api.NewArgs{Dir: dir, Rev: "HEAD", Name: name}); err != nil {
			t.Fatal(err)
		}
		if got := f.read(name, "dep/.git"); strings.Contains(got, main) {
			t.Errorf("revision of the %s: dep/.git = %q leads to the folder's", name, got)
		}
	}
}
