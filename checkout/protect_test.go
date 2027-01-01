package checkout

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stencil-hq/ovnfs/api"
)

func TestProtectApplyDryRunAndNoSnapshotLeak(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{
		".o2/ovnfs.yml":           "protect:\n  - docs/not-to-do.md\n  - docs/*/\n  - \"**/skills/\"\n  - SKILL.md\n",
		"docs/not-to-do.md":       "original ledger\n",
		"docs/v1/guide.md":        "v1 guide\n",
		".omp/skills/SKILL.md":    "original skill\n",
		"nested/skills/helper.go": "package skills\n",
		"src.txt":                 "v1\n",
	})
	ctx := context.Background()
	f.newCheckout(dir, "agent1")

	f.put("agent1", "src.txt", "v2\n")
	f.put("agent1", "docs/not-to-do.md", "tampered ledger\n")
	f.put("agent1", "docs/v1/guide.md", "tampered guide\n")
	f.put("agent1", ".omp/skills/SKILL.md", "tampered skill\n")
	f.put("agent1", "nested/skills/helper.go", "tampered helper\n")

	// Both Apply and Apply --dry-run must refuse with code "conflict" before touching ANY file.
	for _, dry := range []bool{true, false} {
		_, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "agent1", DryRun: dry})
		var coded *Error
		if !errors.As(err, &coded) || coded.Code != "conflict" {
			t.Fatalf("apply dry=%v error = %v, want conflict", dry, err)
		}
		for _, want := range []string{"docs/not-to-do.md", "docs/v1/guide.md", ".omp/skills/SKILL.md", "nested/skills/helper.go"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("apply dry=%v error = %v, missing %q", dry, err, want)
			}
		}
		// Temporary "apply" snapshot MUST be dropped on refusal (no leak).
		ls, err := f.reg.Ls(ctx, api.LsArgs{})
		if err != nil {
			t.Fatal(err)
		}
		for _, snap := range ls.Snapshots {
			if snap.Label == "apply" {
				t.Fatalf("apply dry=%v leaked snapshot %+v", dry, snap)
			}
		}
	}

	// Folder must remain completely untouched.
	gotSrc, err := os.ReadFile(filepath.Join(dir, "src.txt"))
	if err != nil || string(gotSrc) != "v1\n" {
		t.Fatalf("protected refusal wrote src.txt: %q err=%v", gotSrc, err)
	}

	// AllowProtected=true permits dry-run and actual apply.
	dryRep, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "agent1", DryRun: true, AllowProtected: true})
	if err != nil || len(dryRep.Applied) != 5 {
		t.Fatalf("apply --dry-run --allow-protected = %+v, %v", dryRep, err)
	}
	rep, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "agent1", AllowProtected: true})
	if err != nil {
		t.Fatalf("apply --allow-protected: %v", err)
	}
	if len(rep.Applied) != 5 {
		t.Fatalf("applied = %+v, want 5 changes", rep.Applied)
	}
	gotLedger, _ := os.ReadFile(filepath.Join(dir, "docs", "not-to-do.md"))
	if string(gotLedger) != "tampered ledger\n" {
		t.Fatalf("ledger after --allow-protected = %q", gotLedger)
	}
}

func TestProtectApplyBranch(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	f := newFixture(t)
	dir := folder(t, map[string]string{
		".o2/ovnfs.yml":        "protect:\n  - docs/not-to-do.md\n  - .omp/skills/\n",
		"docs/not-to-do.md":    "original\n",
		".omp/skills/SKILL.md": "skill v1\n",
		"src.txt":              "v1\n",
	})
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", "--all")
	gitRun(t, dir, "commit", "-qm", "initial")
	old := gitRun(t, dir, "rev-parse", "HEAD")

	if _, err := f.reg.New(ctx, api.NewArgs{Dir: dir, Name: "work", Rev: "HEAD"}); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	commitInWork := func(msg string, files map[string]string) string {
		git := func(args ...string) string {
			return gitRun(t, work, append([]string{"--git-dir", f.gitdir("work"), "--work-tree", work}, args...)...)
		}
		for p, data := range files {
			f.put("work", p, data)
			write(t, filepath.Join(work, p), data)
			git("add", p)
		}
		git("commit", "-qm", msg)
		return git("rev-parse", "HEAD")
	}

	// Commit touching only an unprotected file succeeds with --branch without --allow-protected.
	safeCommit := commitInWork("safe", map[string]string{"src.txt": "v2\n"})
	rep, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "safe-branch"})
	if err != nil || rep.Commit != safeCommit {
		t.Fatalf("apply --branch safe-branch = %+v, %v", rep, err)
	}

	// Now commit a protected change.
	protectedCommit := commitInWork("protected", map[string]string{"docs/not-to-do.md": "tampered\n"})

	// Refuses both a new branch and the checked-out branch before creating refs or copying objects.
	for _, branch := range []string{"feature", "main"} {
		_, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: branch})
		var coded *Error
		if !errors.As(err, &coded) || coded.Code != "conflict" || !strings.Contains(err.Error(), "docs/not-to-do.md") {
			t.Fatalf("apply --branch %s error = %v, want conflict naming docs/not-to-do.md", branch, err)
		}
	}
	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != old {
		t.Fatalf("main HEAD moved to %s, want %s", got, old)
	}
	if err := exec.Command("git", "-C", dir, "show-ref", "--verify", "--quiet", "refs/heads/feature").Run(); err == nil {
		t.Fatalf("refused apply --branch created refs/heads/feature")
	}
	if err := exec.Command("git", "-C", dir, "cat-file", "-e", protectedCommit+"^{commit}").Run(); err == nil {
		t.Fatalf("refused apply --branch copied commit object %s into source repo", protectedCommit)
	}

	// With --allow-protected, creating the branch succeeds.
	rep, err = f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "feature", AllowProtected: true})
	if err != nil || rep.Commit != protectedCommit || rep.Branch != "feature" {
		t.Fatalf("apply --branch feature --allow-protected = %+v, %v", rep, err)
	}
	if got := gitRun(t, dir, "rev-parse", "refs/heads/feature"); got != protectedCommit {
		t.Fatalf("refs/heads/feature = %s, want %s", got, protectedCommit)
	}
}

func TestProtectLandBeforeCopyCommit(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	f := newFixture(t)
	dir := folder(t, map[string]string{
		".o2/ovnfs.yml":        "protect:\n  - docs/not-to-do.md\n  - .omp/skills/\n",
		"docs/not-to-do.md":    "original\n",
		".omp/skills/SKILL.md": "skill v1\n",
		"src.txt":              "v1\n",
	})
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", "--all")
	gitRun(t, dir, "commit", "-qm", "initial")
	old := gitRun(t, dir, "rev-parse", "HEAD")

	if _, err := f.reg.New(ctx, api.NewArgs{Dir: dir, Name: "work", Rev: "HEAD"}); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	git := func(args ...string) string {
		return gitRun(t, work, append([]string{"--git-dir", f.gitdir("work"), "--work-tree", work}, args...)...)
	}
	for p, data := range map[string]string{"src.txt": "v2\n", ".omp/skills/SKILL.md": "skill v2\n"} {
		f.put("work", p, data)
		write(t, filepath.Join(work, p), data)
		git("add", p)
	}
	git("commit", "-qm", "modify skill")
	tip := git("rev-parse", "HEAD")

	// Land and Land --dry-run must refuse with "conflict" BEFORE copying commit objects or writing files.
	for _, dry := range []bool{true, false} {
		_, err := f.reg.Land(ctx, api.LandArgs{Checkout: "work", DryRun: dry})
		var coded *Error
		if !errors.As(err, &coded) || coded.Code != "conflict" || !strings.Contains(err.Error(), ".omp/skills/SKILL.md") {
			t.Fatalf("land dry=%v error = %v, want conflict naming .omp/skills/SKILL.md", dry, err)
		}
	}
	if err := exec.Command("git", "-C", dir, "cat-file", "-e", tip+"^{commit}").Run(); err == nil {
		t.Fatalf("refused land leaked dangling commit object %s into source .git/objects", tip)
	}
	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != old {
		t.Fatalf("refused land moved HEAD to %s, want %s", got, old)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "src.txt")); string(got) != "v1\n" {
		t.Fatalf("refused land wrote src.txt: %q", got)
	}
	ls, err := f.reg.Ls(ctx, api.LsArgs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, snap := range ls.Snapshots {
		if snap.Label == "apply" {
			t.Fatalf("refused land leaked snapshot %+v", snap)
		}
	}

	// Land --allow-protected succeeds and advances main.
	rep, err := f.reg.Land(ctx, api.LandArgs{Checkout: "work", AllowProtected: true})
	if err != nil || rep.Commit != tip || len(rep.Applied) != 2 {
		t.Fatalf("land --allow-protected = %+v, %v", rep, err)
	}
	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != tip {
		t.Fatalf("HEAD = %s, want %s", got, tip)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, ".omp", "skills", "SKILL.md")); string(got) != "skill v2\n" {
		t.Fatalf("SKILL.md = %q, want skill v2", got)
	}
}

func TestProtectDirOnlyDoesNotMatchRegularFiles(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	f := newFixture(t)
	dir := folder(t, map[string]string{
		".o2/ovnfs.yml": "protect:\n  - docs/*/\n  - skills/\n",
		"docs/guide.md": "v1\n",
		"docs/sub/a.md": "a1\n",
		"skills":        "regular file v1\n",
	})
	if err := os.MkdirAll(filepath.Join(dir, "docs", "dirslot"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.newCheckout(dir, "work")

	// Direct matcher check for dirOnly vs regular file semantics.
	got, err := matchProtectedPaths([]protectedTarget{
		{path: "docs/guide.md", isDir: false},
		{path: "docs/sub/a.md", isDir: false},
		{path: "docs/sub", isDir: true},
		{path: "skills", isDir: false},
	}, []string{"docs/*/", "skills/"})
	if err != nil {
		t.Fatalf("matchProtectedPaths: %v", err)
	}
	if strings.Join(got, ",") != "docs/sub,docs/sub/a.md" {
		t.Fatalf("matchProtectedPaths = %v, want [docs/sub docs/sub/a.md]", got)
	}

	// Regular files docs/guide.md and skills must NOT match dir-only globs docs/*/ or skills/.
	f.put("work", "docs/guide.md", "v2\n")
	f.put("work", "skills", "regular file v2\n")
	rep, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work"})
	if err != nil {
		t.Fatalf("apply regular files matched by dir-only protect globs: %v", err)
	}
	if len(rep.Applied) != 2 {
		t.Fatalf("applied = %+v, want 2 changes", rep.Applied)
	}

	// Replacing protected directory docs/dirslot (from ModeDir) with a file triggers
	// isDir=true matching against docs/*/ and must be refused.
	var s Session
	if err := f.reg.Enter("work", &s); err != nil {
		t.Fatal(err)
	}
	if err := s.FS.Remove("docs/dirslot"); err != nil {
		s.Done()
		t.Fatal(err)
	}
	s.Done()
	f.put("work", "docs/dirslot", "replaced dir with file\n")
	_, err = f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work"})
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != "conflict" || !strings.Contains(err.Error(), "docs/dirslot") {
		t.Fatalf("apply replacing protected dir docs/dirslot = %v, want conflict naming docs/dirslot", err)
	}

	// A file under docs/sub/ matches docs/*/ and must be refused.
	f.put("work", "docs/sub/a.md", "a2\n")
	_, err = f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work"})
	if !errors.As(err, &coded) || coded.Code != "conflict" || !strings.Contains(err.Error(), "docs/sub/a.md") {
		t.Fatalf("apply with docs/sub/a.md = %v, want conflict naming docs/sub/a.md", err)
	}
}

func TestProtectApplyBranchPartialCloneAndCorruptRef(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	f := newFixture(t)

	upstream := folder(t, map[string]string{
		".o2/ovnfs.yml":     "protect:\n  - docs/not-to-do.md\n",
		"docs/not-to-do.md": "v1\n",
		"src.txt":           "v1\n",
	})
	gitRun(t, upstream, "init", "-q", "-b", "main")
	gitRun(t, upstream, "add", "--all")
	gitRun(t, upstream, "commit", "-qm", "initial")

	gitRun(t, upstream, "checkout", "-qb", "other")
	write(t, filepath.Join(upstream, "docs", "not-to-do.md"), "v2 on other\n")
	write(t, filepath.Join(upstream, "unfetched.txt"), "blob missing in partial clone\n")
	gitRun(t, upstream, "add", "--all")
	gitRun(t, upstream, "commit", "-qm", "other branch changes protected file")
	gitRun(t, upstream, "checkout", "-q", "main")
	gitRun(t, upstream, "config", "uploadpack.allowFilter", "true")

	dir := filepath.Join(t.TempDir(), "partial")
	gitRun(t, upstream, "clone", "-q", "--filter=blob:none", "file://"+upstream, dir)
	gitRun(t, dir, "branch", "other", "origin/other")

	if _, err := f.reg.New(ctx, api.NewArgs{Dir: dir, Name: "work", Rev: "HEAD"}); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	git := func(args ...string) string {
		return gitRun(t, work, append([]string{"--git-dir", f.gitdir("work"), "--work-tree", work}, args...)...)
	}
	f.put("work", "src.txt", "v2\n")
	write(t, filepath.Join(work, "src.txt"), "v2\n")
	git("add", "src.txt")
	git("commit", "-qm", "safe change on main")

	// Against refs/heads/other in the partial clone, docs/not-to-do.md differs.
	// branchChangedPaths must resolve refs/heads/other without needing unfetched blobs
	// (instead of failing ResolveRevision and silently falling back to captured.Head).
	_, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "other"})
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != "conflict" || !strings.Contains(err.Error(), "docs/not-to-do.md") {
		t.Fatalf("apply --branch other on partial clone = %v, want conflict naming docs/not-to-do.md", err)
	}

	// A corrupt existing branch ref must return an error rather than silently
	// falling back to captured.Head.
	write(t, filepath.Join(dir, ".git", "refs", "heads", "broken"), "not-a-valid-oid\n")
	_, err = f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "broken"})
	if err == nil {
		t.Fatal("apply --branch broken = nil error, want error for corrupt ref")
	}
	if errors.As(err, &coded) && coded.Code == "conflict" {
		t.Fatalf("apply --branch broken = %v, want non-conflict ref error", err)
	}
}

func TestProtectFailsClosedOnInvalidPattern(t *testing.T) {
	if _, err := matchProtectedPaths([]protectedTarget{{path: "a.txt"}}, []string{"tracked"}); err == nil {
		t.Fatal("matchProtectedPaths accepted keyword pattern, want error")
	}
	if _, err := matchProtectedPaths(nil, []string{"[bad"}); err == nil {
		t.Fatal("matchProtectedPaths accepted invalid glob even with empty paths, want fail-closed error")
	}
}

func TestProtectApplyBranchSubmoduleGitlink(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	f := newFixture(t)
	dir := folder(t, map[string]string{
		".o2/ovnfs.yml": "protect:\n  - sub\n",
		"src.txt":       "v1\n",
	})
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", "--all")
	sub1 := strings.Repeat("1", 40)
	sub2 := strings.Repeat("2", 40)
	gitRun(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+sub1+",sub")
	gitRun(t, dir, "commit", "-qm", "initial")
	old := gitRun(t, dir, "rev-parse", "HEAD")

	if _, err := f.reg.New(ctx, api.NewArgs{Dir: dir, Name: "work", Rev: "HEAD"}); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	git := func(args ...string) string {
		return gitRun(t, work, append([]string{"--git-dir", f.gitdir("work"), "--work-tree", work}, args...)...)
	}
	git("update-index", "--cacheinfo", "160000,"+sub2+",sub")
	git("commit", "-qm", "bump protected gitlink")
	tip := git("rev-parse", "HEAD")

	for _, branch := range []string{"feature", "main"} {
		_, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: branch})
		var coded *Error
		if !errors.As(err, &coded) || coded.Code != "conflict" || !strings.Contains(err.Error(), "sub") {
			t.Fatalf("apply --branch %s error = %v, want conflict naming sub", branch, err)
		}
	}
	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != old {
		t.Fatalf("main HEAD moved to %s, want %s", got, old)
	}
	if err := exec.Command("git", "-C", dir, "show-ref", "--verify", "--quiet", "refs/heads/feature").Run(); err == nil {
		t.Fatalf("refused apply --branch created refs/heads/feature")
	}
	if err := exec.Command("git", "-C", dir, "cat-file", "-e", tip+"^{commit}").Run(); err == nil {
		t.Fatalf("refused apply --branch copied commit object %s into source repo", tip)
	}

	// With --allow-protected, creating the branch succeeds.
	rep, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "feature", AllowProtected: true})
	if err != nil || rep.Commit != tip || rep.Branch != "feature" {
		t.Fatalf("apply --branch feature --allow-protected = %+v, %v", rep, err)
	}
	if got := gitRun(t, dir, "rev-parse", "refs/heads/feature"); got != tip {
		t.Fatalf("refs/heads/feature = %s, want %s", got, tip)
	}
}

func TestProtectApplyBranchSHA256PartialClone(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	f := newFixture(t)

	upstream := folder(t, map[string]string{
		".o2/ovnfs.yml":     "protect:\n  - docs/not-to-do.md\n",
		"docs/not-to-do.md": "v1\n",
		"src.txt":           "v1\n",
	})
	gitRun(t, upstream, "init", "--object-format=sha256", "-q", "-b", "main")
	gitRun(t, upstream, "add", "--all")
	gitRun(t, upstream, "commit", "-qm", "initial")

	gitRun(t, upstream, "checkout", "-qb", "other")
	write(t, filepath.Join(upstream, "docs", "not-to-do.md"), "v2 on other\n")
	write(t, filepath.Join(upstream, "unfetched.txt"), "sha256 blob missing in partial clone\n")
	gitRun(t, upstream, "add", "--all")
	gitRun(t, upstream, "commit", "-qm", "other branch changes protected file")
	gitRun(t, upstream, "checkout", "-q", "main")
	gitRun(t, upstream, "config", "uploadpack.allowFilter", "true")

	dir := filepath.Join(t.TempDir(), "partial-sha256")
	gitRun(t, upstream, "clone", "-q", "--filter=blob:none", "file://"+upstream, dir)
	gitRun(t, dir, "branch", "other", "origin/other")
	// Confirm other's blob really is absent locally in the partial clone.
	checkMissing := exec.Command("git", "-C", dir, "cat-file", "-e", "other:unfetched.txt")
	checkMissing.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
	if err := checkMissing.Run(); err == nil {
		t.Fatal("partial clone unexpectedly fetched other:unfetched.txt blob")
	}
	// Bump worktree mtimes past .git/index so folder capture hashes file bytes
	// into the SHA-1 content store rather than borrowing SHA-256 index OIDs.
	future := time.Now().Add(2 * time.Second)
	for _, rel := range []string{".o2/ovnfs.yml", "docs/not-to-do.md", "src.txt"} {
		if err := os.Chtimes(filepath.Join(dir, filepath.FromSlash(rel)), future, future); err != nil {
			t.Fatal(err)
		}
	}

	f.newCheckout(dir, "work")
	work := t.TempDir()
	git := func(args ...string) string {
		return gitRun(t, work, append([]string{"--git-dir", f.gitdir("work"), "--work-tree", work}, args...)...)
	}
	f.put("work", "src.txt", "v2\n")
	write(t, filepath.Join(work, "src.txt"), "v2\n")
	git("add", "src.txt")
	git("commit", "-qm", "safe change on main")
	tip := git("rev-parse", "HEAD")

	// Against refs/heads/other in the SHA-256 partial clone, unfetched.txt's blob
	// is missing locally; branchChangedPaths must diff trees without opening blobs
	// and refuse on the protected docs/not-to-do.md difference.
	_, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "other"})
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != "conflict" || !strings.Contains(err.Error(), "docs/not-to-do.md") {
		t.Fatalf("apply --branch other on SHA-256 partial clone = %v, want conflict naming docs/not-to-do.md", err)
	}
	if err := exec.Command("git", "-C", dir, "cat-file", "-e", tip+"^{commit}").Run(); err == nil {
		t.Fatalf("refused apply --branch copied commit object %s into source repo", tip)
	}

	// Applying the unprotected change to a new branch succeeds on the SHA-256 partial clone.
	rep, err := f.reg.Apply(ctx, api.ApplyArgs{Checkout: "work", Branch: "safe-branch"})
	if err != nil || rep.Commit != tip {
		t.Fatalf("apply --branch safe-branch on SHA-256 partial clone = %+v, %v", rep, err)
	}
}

func TestProtectLandReplacingCapturedEmptyDirBeforeCopyCommit(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	f := newFixture(t)
	dir := folder(t, map[string]string{
		".o2/ovnfs.yml": "protect:\n  - docs/*/\n",
		"src.txt":       "v1\n",
	})
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "add", "--all")
	gitRun(t, dir, "commit", "-qm", "initial")
	old := gitRun(t, dir, "rev-parse", "HEAD")
	if err := os.MkdirAll(filepath.Join(dir, "docs", "dirslot"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Capture the live folder (not Rev: "HEAD") so empty directory docs/dirslot
	// is recorded as ModeDir in the checkout's base capture.
	f.newCheckout(dir, "work")

	var s Session
	if err := f.reg.Enter("work", &s); err != nil {
		t.Fatal(err)
	}
	if err := s.FS.Remove("docs/dirslot"); err != nil {
		s.Done()
		t.Fatal(err)
	}
	s.Done()

	work := t.TempDir()
	git := func(args ...string) string {
		return gitRun(t, work, append([]string{"--git-dir", f.gitdir("work"), "--work-tree", work}, args...)...)
	}
	f.put("work", "docs/dirslot", "file replacing protected dir\n")
	write(t, filepath.Join(work, "docs", "dirslot"), "file replacing protected dir\n")
	git("add", "docs/dirslot")
	git("commit", "-qm", "replace captured empty dir with file")
	tip := git("rev-parse", "HEAD")

	// Land and Land --dry-run must refuse with "conflict" BEFORE CopyCommit.
	for _, dry := range []bool{true, false} {
		_, err := f.reg.Land(ctx, api.LandArgs{Checkout: "work", DryRun: dry})
		var coded *Error
		if !errors.As(err, &coded) || coded.Code != "conflict" || !strings.Contains(err.Error(), "docs/dirslot") {
			t.Fatalf("land dry=%v replacing captured empty dir error = %v, want conflict naming docs/dirslot", dry, err)
		}
	}
	if err := exec.Command("git", "-C", dir, "cat-file", "-e", tip+"^{commit}").Run(); err == nil {
		t.Fatalf("refused land leaked dangling commit object %s into source .git/objects", tip)
	}
	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != old {
		t.Fatalf("refused land moved HEAD to %s, want %s", got, old)
	}
	if info, err := os.Stat(filepath.Join(dir, "docs", "dirslot")); err != nil || !info.IsDir() {
		t.Fatalf("docs/dirslot stat = %v, %v; want untouched directory", info, err)
	}
	ls, err := f.reg.Ls(ctx, api.LsArgs{})
	if err != nil {
		t.Fatal(err)
	}
	for _, snap := range ls.Snapshots {
		if snap.Label == "apply" {
			t.Fatalf("refused land leaked snapshot %+v", snap)
		}
	}
}
