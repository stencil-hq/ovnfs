package source

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stencil-hq/ovnfs/rules"
)

func TestExplainWithOptionsMissingDirAndAncestors(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, ".gitignore"), "custom_cache/\n")
	write(t, filepath.Join(dir, "app", "main.go"), "package main\n")

	domains, err := NewDomains(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	set := rules.Set{Rules: rules.Builtins()}
	view := Dir(dir)

	// Missing leaf without trailing slash is classified by name.
	dec, exists, mixed := ExplainWithOptions(view, domains, set, "node_modules", false)
	if exists || dec.Class != rules.Source || len(mixed) != 0 {
		t.Fatalf("node_modules (name-only) = %+v exists=%v mixed=%v, want missing source", dec, exists, mixed)
	}

	// Missing leaf with assumeDir=true matches dir-only rules.
	dec, exists, mixed = ExplainWithOptions(view, domains, set, "node_modules", true)
	if exists || dec.Class != rules.Cache || dec.At != "node_modules" || len(mixed) != 0 {
		t.Fatalf("node_modules/ = %+v exists=%v mixed=%v, want missing cache at node_modules", dec, exists, mixed)
	}

	// Missing nested directory under a missing cache ancestor evaluates the ancestor as a dir.
	dec, exists, _ = ExplainWithOptions(view, domains, set, "node_modules/sub", true)
	if exists || dec.Class != rules.Cache || dec.At != "node_modules" {
		t.Fatalf("node_modules/sub/ = %+v exists=%v, want missing cache at node_modules", dec, exists)
	}

	// Missing nested file under a missing cache ancestor also treats the ancestor as a dir.
	dec, exists, _ = ExplainWithOptions(view, domains, set, "node_modules/sub/pkg.json", false)
	if exists || dec.Class != rules.Cache || dec.At != "node_modules" {
		t.Fatalf("node_modules/sub/pkg.json = %+v exists=%v, want missing cache at node_modules", dec, exists)
	}

	// Missing nested directory matching a trailing-slash .gitignore rule honors assumeDir.
	dec, exists, _ = ExplainWithOptions(view, domains, set, "app/custom_cache", false)
	if exists || dec.Class != rules.Source {
		t.Fatalf("app/custom_cache (name-only) = %+v exists=%v, want missing source", dec, exists)
	}
	dec, exists, _ = ExplainWithOptions(view, domains, set, "app/custom_cache", true)
	if exists || dec.Class != rules.Cache || dec.At != "app/custom_cache" {
		t.Fatalf("app/custom_cache/ = %+v exists=%v, want missing cache at app/custom_cache", dec, exists)
	}
}

func TestExplainWithOptionsNestedJJAndGit(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, ".gitignore"), "sub/.jj/\n")
	write(t, filepath.Join(dir, ".jj", "repo", "store"), "root jj\n")
	write(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/main\n")
	write(t, filepath.Join(dir, "keep.txt"), "ok\n")
	write(t, filepath.Join(dir, "sub", "keep.txt"), "ok\n")
	write(t, filepath.Join(dir, "sub", ".git", "HEAD"), "ref: refs/heads/main\n")
	write(t, filepath.Join(dir, "sub", ".jj", "state"), "nested jj\n")

	domains, err := NewDomains(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	set := rules.Set{Rules: rules.Builtins()}
	view := Dir(dir)

	// Root skips both .git and .jj; all other direct entries are source.
	dec, exists, mixed := ExplainWithOptions(view, domains, set, "", false)
	if !exists || dec.Class != rules.Source || len(mixed) != 0 {
		t.Fatalf("root = %+v exists=%v mixed=%v, want existing source with no mixed children", dec, exists, mixed)
	}

	// Nested directory skips .git, but classifies nested .jj normally.
	dec, exists, mixed = ExplainWithOptions(view, domains, set, "sub", false)
	if !exists || dec.Class != rules.Source {
		t.Fatalf("sub = %+v exists=%v, want existing source", dec, exists)
	}
	if !slices.Equal(mixed, []string{"cache"}) {
		t.Fatalf("sub mixed = %v, want [cache] from nested sub/.jj", mixed)
	}
}

func TestExplainWithOptionsNestedGitRepoRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	root := t.TempDir()
	runGit(t, root, "init", "-q")
	write(t, filepath.Join(root, ".gitignore"), "outer_ignored.txt\n")
	write(t, filepath.Join(root, "root.txt"), "root\n")
	runGit(t, root, "add", ".gitignore", "root.txt")
	runGit(t, root, "commit", "-qm", "root init")

	sub := filepath.Join(root, "sub")
	write(t, filepath.Join(sub, ".gitignore"), "out/\nscratch.tmp\n")
	write(t, filepath.Join(sub, "outer_ignored.txt"), "tracked in sub\n")
	write(t, filepath.Join(sub, "out", "a.o"), "bin\n")
	write(t, filepath.Join(sub, "scratch.tmp"), "tmp\n")
	runGit(t, sub, "init", "-q")
	runGit(t, sub, "add", ".gitignore", "outer_ignored.txt")
	runGit(t, sub, "commit", "-qm", "sub init")

	// Start with only the outer root domain opened, as checkout.Registry.folder does.
	domains, err := NewDomains(root, []Repo{{Path: ""}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	view := Dir(root)
	domains.Discover(view, "sub")
	if !domains.IsRepoRoot("sub") {
		t.Fatalf("expected Discover to open nested repo domain %q", "sub")
	}

	dec, exists, mixed := ExplainWithOptions(view, domains, rules.Set{Rules: rules.Builtins()}, "sub", false)
	if !exists || dec.Class != rules.Source {
		t.Fatalf("sub = %+v exists=%v, want existing source", dec, exists)
	}
	if !slices.Equal(mixed, []string{"cache", "local"}) {
		t.Fatalf("sub mixed = %v, want [cache local]", mixed)
	}

	// A fake .git entry under a subdirectory of an outer repo must not bind the
	// outer repo as a nested domain, and empty d.root must not probe cwd.
	write(t, filepath.Join(root, "fake", ".git"), "not-a-gitdir\n")
	domains.Discover(view, "fake")
	if domains.IsRepoRoot("fake") {
		t.Fatalf("Discover falsely bound outer repo as nested domain at %q", "fake")
	}
	emptyRoot, err := NewDomains("", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyRoot.Discover(view, "sub")
	if emptyRoot.IsRepoRoot("sub") {
		t.Fatalf("Discover with empty root should not probe or add %q", "sub")
	}
}

// countingView wraps Dir and counts Lstat calls on child paths to verify early exit.
type countingView struct {
	Dir
	lstats int
}

func (v *countingView) Lstat(p string) (os.FileInfo, error) {
	v.lstats++
	return v.Dir.Lstat(p)
}

func TestExplainWithOptionsEarlyExitAllThreeClasses(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "d", "01-cache", "CACHEDIR.TAG"), "Signature: 8a477f597d28d172789f06886806bc55\n")
	write(t, filepath.Join(dir, "d", "02-hidden.txt"), "hide\n")
	write(t, filepath.Join(dir, "d", "03-local.txt"), "local\n")
	// Add extra directories that would trigger CACHEDIR.TAG Lstats if the loop didn't early-exit.
	for _, name := range []string{"04-extra-a", "05-extra-b", "06-extra-c", "07-extra-d"} {
		write(t, filepath.Join(dir, "d", name, "keep.txt"), "ok\n")
	}

	extra, err := rules.Parse("hidden d/02-hidden.txt\nlocal d/03-local.txt\n", "test", 1)
	if err != nil {
		t.Fatal(err)
	}
	set := rules.Set{Rules: append(extra, rules.Builtins()...)}
	domains, err := NewDomains(dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	view := &countingView{Dir: Dir(dir)}
	dec, exists, mixed := ExplainWithOptions(view, domains, set, "d", false)
	if !exists || dec.Class != rules.Source {
		t.Fatalf("d = %+v exists=%v, want existing source", dec, exists)
	}
	if !slices.Equal(mixed, []string{"cache", "hidden", "local"}) {
		t.Fatalf("d mixed = %v, want [cache hidden local]", mixed)
	}
	// Extra dirs 04..07 must not be inspected for CACHEDIR.TAG / pyvenv.cfg after all 3 classes are found.
	if view.lstats > 6 {
		t.Fatalf("lstats = %d, expected early exit once all 3 non-source classes were found", view.lstats)
	}
}
