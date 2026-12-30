package checkout

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
)

func TestBaseReuseFolderAndRestart(t *testing.T) {
	f := newFixture(t)
	dir := folder(t, map[string]string{"nested/file": "captured\n"})
	old := time.Unix(123456789, 0)
	if err := os.Chtimes(filepath.Join(dir, "nested/file"), old, old); err != nil {
		t.Fatal(err)
	}
	first := f.newCheckout(dir, "first")
	second := f.newCheckout(dir, "second")
	if first.Checkout.Base != second.Checkout.Base {
		t.Fatalf("unchanged folder bases differ: %s, %s", first.Checkout.Base, second.Checkout.Base)
	}
	if second.Capture == nil || second.Capture.Hashed != 0 {
		t.Fatalf("unchanged source content was rehashed: %+v", second.Capture)
	}
	captures, err := filepath.Glob(filepath.Join(f.state, "bases", "*", "capture.idx"))
	if err != nil || len(captures) != 1 {
		t.Fatalf("capture files = %v, %v", captures, err)
	}
	f.reg.mu.RLock()
	lineage := len(f.reg.lineage)
	f.reg.mu.RUnlock()
	if lineage != 0 || second.Checkout.Parent != "" {
		t.Fatalf("base reuse added lineage: %d, parent %q", lineage, second.Checkout.Parent)
	}
	if err := f.reg.Rm(context.Background(), api.RmArgs{Checkout: "first"}); err != nil {
		t.Fatal(err)
	}
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	third := f.newCheckout(dir, "third")
	if third.Checkout.Base != second.Checkout.Base {
		t.Fatalf("restart lost base reuse: %s, %s", second.Checkout.Base, third.Checkout.Base)
	}
	if err := f.reg.Rm(context.Background(), api.RmArgs{Checkout: "second"}); err != nil {
		t.Fatal(err)
	}
	if got := f.read("third", "nested/file"); got != "captured\n" {
		t.Fatalf("remaining checkout = %q", got)
	}
}

// Folder edits that leave the inode, size and mtime alone must reach neither
// a running checkout nor one reopened from the same capture.
func TestSourceIsolationAfterFolderEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not retain Unix permissions")
	}
	f := newFixture(t)
	dir := folder(t, map[string]string{"src/run.sh": "echo hi\n", "conf": "version = 1\n"})
	script, conf := filepath.Join(dir, "src/run.sh"), filepath.Join(dir, "conf")
	if err := os.Chmod(script, 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(conf)
	if err != nil {
		t.Fatal(err)
	}
	f.newCheckout(dir, "old")
	if got := f.read("old", "conf"); got != "version = 1\n" {
		t.Fatalf("initial read = %q", got)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, conf, "version = 2\n")
	if err := os.Chtimes(conf, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}

	check := func() {
		t.Helper()
		if got := f.read("old", "conf"); got != "version = 1\n" {
			t.Errorf("previously read file = %q", got)
		}
		var s Session
		if err := f.reg.Enter("old", &s); err != nil {
			t.Fatal(err)
		}
		defer s.Done()
		if info, err := s.FS.Lstat("src/run.sh"); err != nil || info.Mode().Perm() != 0o640 {
			t.Errorf("script stat = %v, %v", info, err)
		}
		if list, err := s.FS.ReadDir("src"); err != nil || len(list) != 1 || list[0].Mode().Perm() != 0o640 {
			t.Errorf("script listing = %v, %v", list, err)
		}
	}
	check()
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	check()

	var s Session
	if err := f.reg.Enter("old", &s); err != nil {
		t.Fatal(err)
	}
	defer s.Done()
	for _, p := range []string{"conf", "src/run.sh"} {
		file, err := s.FS.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = file.Write([]byte("# mine\n"))
		if closeErr := file.Close(); err != nil || closeErr != nil {
			t.Fatalf("append %s: %v, close: %v", p, err, closeErr)
		}
	}
	if got := f.read("old", "conf"); got != "version = 1\n# mine\n" {
		t.Errorf("copied up content = %q", got)
	}
	if info, err := s.FS.Lstat("src/run.sh"); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("copied up stat = %v, %v", info, err)
	}
}

func TestBaseReuseInvalidatesCapturedMetadata(t *testing.T) {
	cases := []struct {
		name   string
		change func(*testing.T, string)
	}{
		{"content", func(t *testing.T, dir string) { write(t, filepath.Join(dir, "nested/file"), "changed!\n") }},
		{"content with restored mtime", func(t *testing.T, dir string) {
			name := filepath.Join(dir, "nested/file")
			info, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			write(t, name, "changed!\n")
			if err := os.Chtimes(name, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{"change time only", func(t *testing.T, dir string) {
			name := filepath.Join(dir, "nested/file")
			info, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			write(t, name, "original\n")
			if err := os.Chtimes(name, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}},
		{"mtime", func(t *testing.T, dir string) {
			stamp := time.Unix(123456789, 0)
			if err := os.Chtimes(filepath.Join(dir, "nested/file"), stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}},
		{"directory mtime", func(t *testing.T, dir string) {
			stamp := time.Unix(123456789, 0)
			if err := os.Chtimes(filepath.Join(dir, "nested"), stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}},
		{"mode", func(t *testing.T, dir string) {
			if runtime.GOOS == "windows" {
				t.Skip("Windows does not retain Unix permissions")
			}
			if err := os.Chmod(filepath.Join(dir, "nested/file"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"added", func(t *testing.T, dir string) { write(t, filepath.Join(dir, "nested/added"), "new\n") }},
		{"deleted", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "nested/file")); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			dir := folder(t, map[string]string{"nested/file": "original\n"})
			first := f.newCheckout(dir, "first")
			root, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(t, dir)
			// A root-mtime shortcut must not hide changes below a source directory.
			if err := os.Chtimes(dir, root.ModTime(), root.ModTime()); err != nil {
				t.Fatal(err)
			}
			second := f.newCheckout(dir, "second")
			if first.Checkout.Base == second.Checkout.Base {
				t.Fatal("changed capture reused its old base")
			}
			third := f.newCheckout(dir, "third")
			if third.Checkout.Base != second.Checkout.Base {
				// A recapture (third.Capture.Seconds > 0) reuses second only by its
				// ReuseKey, which a capture with warnings does not get.
				t.Fatalf("new unchanged capture did not become reusable: first %s, second %s (warnings %q), third %s (capture %+v, warnings %q)",
					first.Checkout.Base, second.Checkout.Base, second.Warnings, third.Checkout.Base, third.Capture, third.Warnings)
			}
		})
	}
}

func TestBaseReuseChecksManifestAndRules(t *testing.T) {
	f := newFixture(t)
	dir := folder(t, map[string]string{"file": "content\n"})
	home := t.TempDir()
	f.reg.config.UserHome = home
	write(t, filepath.Join(home, ".o2/ovnfs.yml"), "env:\n  image: first\n")
	first := f.newCheckout(dir, "first")
	write(t, filepath.Join(home, ".o2/ovnfs.yml"), "env:\n  image: second\n")
	second := f.newCheckout(dir, "second")
	if first.Checkout.Base == second.Checkout.Base {
		t.Fatal("changed resolved manifest reused its old base")
	}
	third := f.newCheckout(dir, "third", "local /file")
	if third.Checkout.Base == second.Checkout.Base {
		t.Fatal("changed classification rules reused their old base")
	}
}

func TestBaseReuseGitPreservesIndependentState(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"file": "tracked\n", "staged": "initial\n"})
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-qm", "initial")
	write(t, filepath.Join(dir, "untracked"), "untracked\n")
	first := f.newCheckout(dir, "first")
	second := f.newCheckout(dir, "second")
	if first.Checkout.Base != second.Checkout.Base {
		t.Fatal("unchanged root git repository did not share its base")
	}
	// Private refs and indexes must remain independent despite the shared base.
	gitRun(t, dir, "--git-dir="+f.gitdir("first"), "symbolic-ref", "HEAD", "refs/heads/private")
	gitRun(t, dir, "--git-dir="+f.gitdir("first"), "update-index", "--force-remove", "staged")
	if got := gitRun(t, dir, "--git-dir="+f.gitdir("second"), "symbolic-ref", "HEAD"); got != "refs/heads/main" {
		t.Fatalf("second checkout HEAD = %q", got)
	}
	if got := gitRun(t, dir, "--git-dir="+f.gitdir("second"), "ls-files", "staged"); got != "staged" {
		t.Fatalf("second checkout index lost staged: %q", got)
	}
	third := f.newCheckout(dir, "third")
	if third.Checkout.Base != first.Checkout.Base {
		t.Fatal("private git changes invalidated the source's reusable base")
	}
	write(t, filepath.Join(dir, "untracked"), "modified\n")
	fourth := f.newCheckout(dir, "fourth")
	if fourth.Checkout.Base == third.Checkout.Base {
		t.Fatal("untracked change reused stale base")
	}
	gitRun(t, dir, "update-index", "--assume-unchanged", "file")
	fifth := f.newCheckout(dir, "fifth")
	if fifth.Checkout.Base == fourth.Checkout.Base {
		t.Fatal("changed git index reused stale base")
	}
	gitRun(t, dir, "config", "reuse.marker", "changed")
	sixth := f.newCheckout(dir, "sixth")
	if sixth.Checkout.Base == fifth.Checkout.Base {
		t.Fatal("changed git config reused stale base")
	}
	gitRun(t, dir, "branch", "another")
	seventh := f.newCheckout(dir, "seventh")
	if seventh.Checkout.Base == sixth.Checkout.Base {
		t.Fatal("changed git refs reused stale base")
	}
	gitRun(t, dir, "commit", "--allow-empty", "-qm", "new revision")
	eighth := f.newCheckout(dir, "eighth")
	if eighth.Checkout.Base == seventh.Checkout.Base {
		t.Fatal("changed git revision reused stale base")
	}
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	ninth := f.newCheckout(dir, "ninth")
	if ninth.Checkout.Base != eighth.Checkout.Base {
		t.Fatal("restart lost git base reuse")
	}
	if got := f.read("second", "untracked"); got != "untracked\n" {
		t.Fatalf("old git capture content = %q", got)
	}
}

// TestCheckoutReftable opens checkouts of a reftable repository: git works in
// them, a branch made since the last capture shows in the next, and a checkout of
// a branch is on that branch.
func TestCheckoutReftable(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGit(t)
	dir := folder(t, map[string]string{"file": "tracked\n"})
	if out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "main", "--ref-format=reftable").CombinedOutput(); err != nil {
		t.Skipf("git has no reftable support: %s", out)
	}
	f := newFixture(t)
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-qm", "initial")
	head := gitRun(t, dir, "rev-parse", "HEAD")
	f.newCheckout(dir, "first")
	if got := gitRun(t, dir, "--git-dir="+f.gitdir("first"), "rev-parse", "HEAD"); got != head {
		t.Fatalf("checkout HEAD = %s, want %s", got, head)
	}
	gitRun(t, dir, "branch", "topic")
	f.newCheckout(dir, "second")
	if got := gitRun(t, dir, "--git-dir="+f.gitdir("second"), "rev-parse", "topic"); got != head {
		t.Fatalf("new branch = %s, want %s", got, head)
	}
	for rev, want := range map[string]string{"topic": "topic", "HEAD~0": "HEAD"} {
		reply, err := f.reg.New(context.Background(), api.NewArgs{Dir: dir, Rev: rev})
		if err != nil {
			t.Fatal(err)
		}
		gitdir := "--git-dir=" + f.gitdir(reply.Checkout.Name)
		if got := gitRun(t, dir, gitdir, "rev-parse", "--abbrev-ref", "HEAD"); got != want {
			t.Errorf("checkout of %s is on %s, want %s", rev, got, want)
		}
		if got := gitRun(t, dir, gitdir, "rev-parse", "HEAD"); got != head {
			t.Errorf("checkout of %s: HEAD = %s, want %s", rev, got, head)
		}
	}
}

func TestBaseReuseBypassesRevisionAndTake(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{"file": "tracked\n"})
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-qm", "initial")
	first := f.newCheckout(dir, "first")
	for i, args := range []api.NewArgs{
		{Dir: dir, Name: "revision", Rev: "HEAD"},
		{Dir: dir, Name: "take", Take: []string{".:file"}},
	} {
		reply, err := f.reg.New(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		if reply.Checkout.Base == first.Checkout.Base {
			t.Fatalf("special capture %d reused ordinary base", i)
		}
		f.reg.mu.RLock()
		key := f.reg.bases[reply.Checkout.Base].view.Meta().ReuseKey
		f.reg.mu.RUnlock()
		if key != "" {
			t.Fatalf("special capture %d was marked reusable", i)
		}
	}
	last := f.newCheckout(dir, "last")
	if last.Checkout.Base != first.Checkout.Base {
		t.Fatal("ordinary create did not return to ordinary base")
	}
}

func TestBaseReuseConcurrentCreateAndRemoval(t *testing.T) {
	f := newFixture(t)
	dir := folder(t, map[string]string{"file": "content\n"})
	f.newCheckout(dir, "seed")
	start := make(chan struct{})
	errors := make(chan error, 9)
	for i := range 8 {
		go func(i int) {
			<-start
			_, err := f.reg.New(context.Background(), api.NewArgs{Dir: dir, Name: fmt.Sprintf("copy-%d", i)})
			errors <- err
		}(i)
	}
	go func() {
		<-start
		errors <- f.reg.Rm(context.Background(), api.RmArgs{Checkout: "seed"})
	}()
	close(start)
	for range 9 {
		if err := <-errors; err != nil {
			t.Fatal(err)
		}
	}
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	for i := range 8 {
		if got := f.read(fmt.Sprintf("copy-%d", i), "file"); got != "content\n" {
			t.Fatalf("copy-%d content after reopen = %q", i, got)
		}
	}
}

func TestBaseReuseRecoveryKeepsReferencedBase(t *testing.T) {
	f := newFixture(t)
	dir := folder(t, map[string]string{"file": "content\n"})
	first := f.newCheckout(dir, "first")
	f.newCheckout(dir, "second")
	f.reg.mu.Lock()
	f.reg.intents["interrupted"] = diskIntent{Op: "creating", Checkout: "interrupted", Layer: first.Checkout.Base}
	err := f.reg.persistLocked()
	f.reg.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	for _, name := range []string{"first", "second"} {
		if got := f.read(name, "file"); got != "content\n" {
			t.Fatalf("%s after recovery = %q", name, got)
		}
	}
	third := f.newCheckout(dir, "third")
	if third.Checkout.Base != first.Checkout.Base {
		t.Fatal("recovery removed reusable capture")
	}
}
