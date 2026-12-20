package checkout

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stencil-hq/ovnfs/api"
)

func TestExplainTrailingSlashAndMixedChildren(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{
		".gitignore":            "build/cache_sub/\nbuild/tmp.log\n",
		"build/tracked.txt":     "keep\n",
		"build/cache_sub/obj.o": "bin\n",
		"build/tmp.log":         "log\n",
	})
	ctx := context.Background()

	// Missing directory with IsDir=false falls back to name-only classification.
	rName, err := f.reg.Explain(ctx, api.ExplainArgs{Dir: dir, Path: "node_modules"})
	if err != nil {
		t.Fatalf("explain node_modules: %v", err)
	}
	if rName.Exists || rName.Class != "source" {
		t.Fatalf("explain node_modules (name-only) = %+v, want missing source", rName)
	}

	// Missing directory with IsDir=true (from trailing "/") matches builtin cache dir rule.
	rDir, err := f.reg.Explain(ctx, api.ExplainArgs{Dir: dir, Path: "node_modules", IsDir: true})
	if err != nil {
		t.Fatalf("explain node_modules/: %v", err)
	}
	if rDir.Exists || rDir.Class != "cache" || rDir.At != "node_modules" {
		t.Fatalf("explain node_modules/ (IsDir) = %+v, want missing cache at node_modules", rDir)
	}

	// Missing nested directory under a missing cache dir resolves at the ancestor.
	rNested, err := f.reg.Explain(ctx, api.ExplainArgs{Dir: dir, Path: "node_modules/sub", IsDir: true})
	if err != nil {
		t.Fatalf("explain node_modules/sub/: %v", err)
	}
	if rNested.Exists || rNested.Class != "cache" || rNested.At != "node_modules" {
		t.Fatalf("explain node_modules/sub/ = %+v, want missing cache at node_modules", rNested)
	}

	// Existing mixed parent dir resolves to source and annotates its non-source child classes.
	rMixed, err := f.reg.Explain(ctx, api.ExplainArgs{Dir: dir, Path: "build"})
	if err != nil {
		t.Fatalf("explain build: %v", err)
	}
	if !rMixed.Exists || rMixed.Class != "source" {
		t.Fatalf("explain build = %+v, want existing source", rMixed)
	}
	if !slices.Equal(rMixed.MixedChildren, []string{"cache", "local"}) {
		t.Fatalf("explain build MixedChildren = %v, want [cache local]", rMixed.MixedChildren)
	}

	// Explaining the same mixed directory inside a checkout also inspects overlay children.
	f.newCheckout(dir, "work")
	rCheckout, err := f.reg.Explain(ctx, api.ExplainArgs{Checkout: "work", Path: "build"})
	if err != nil {
		t.Fatalf("explain checkout build: %v", err)
	}
	if !rCheckout.Exists || rCheckout.Class != "source" {
		t.Fatalf("explain checkout build = %+v, want existing source", rCheckout)
	}
	if !slices.Equal(rCheckout.MixedChildren, []string{"cache", "local"}) {
		t.Fatalf("explain checkout build MixedChildren = %v, want [cache local]", rCheckout.MixedChildren)
	}

	// Missing directory with trailing slash inside a checkout also honors IsDir.
	rCheckoutDir, err := f.reg.Explain(ctx, api.ExplainArgs{Checkout: "work", Path: "node_modules", IsDir: true})
	if err != nil {
		t.Fatalf("explain checkout node_modules/: %v", err)
	}
	if rCheckoutDir.Exists || rCheckoutDir.Class != "cache" {
		t.Fatalf("explain checkout node_modules/ = %+v, want missing cache", rCheckoutDir)
	}
}

func TestExplainOverlayFakeGitAndNestedRepoRoot(t *testing.T) {
	isolateGit(t)
	f := newFixture(t)
	dir := folder(t, map[string]string{
		".gitignore":       "sub/ignored.log\n",
		"sub/tracked.txt":  "keep\n",
		"sub/ignored.log":  "log\n",
		"root_tracked.txt": "root\n",
	})
	gitRun(t, dir, "init", "-q")
	gitRun(t, dir, "add", ".gitignore", "sub/tracked.txt", "root_tracked.txt")
	gitRun(t, dir, "commit", "-qm", "init")

	f.newCheckout(dir, "work")
	h, err := f.reg.lookupCheckout("work")
	if err != nil {
		t.Fatalf("lookupCheckout: %v", err)
	}
	baseDomains := h.base.view.Domains()
	if baseDomains.IsRepoRoot("sub") || len(baseDomains.Repos()) != 1 {
		t.Fatalf("initial base domains = %+v, want only root repo", baseDomains.Repos())
	}

	// Creating sub/.git inside the checkout overlay must NOT bind the outer git
	// repo as a nested domain or mutate shared base Domains().
	f.put("work", "sub/.git/HEAD", "ref: refs/heads/main\n")
	ctx := context.Background()
	rSub, err := f.reg.Explain(ctx, api.ExplainArgs{Checkout: "work", Path: "sub"})
	if err != nil {
		t.Fatalf("explain checkout sub: %v", err)
	}
	if !rSub.Exists || rSub.Class != "source" {
		t.Fatalf("explain checkout sub = %+v, want existing source", rSub)
	}
	if !slices.Equal(rSub.MixedChildren, []string{"local"}) {
		t.Fatalf("explain checkout sub MixedChildren = %v, want [local]", rSub.MixedChildren)
	}
	if baseDomains.IsRepoRoot("sub") || len(baseDomains.Repos()) != 1 {
		t.Fatalf("base domains mutated after checkout explain: %+v", baseDomains.Repos())
	}

	// Folder explain at a real nested repo root must still detect the nested repo cleanly.
	nested := filepath.Join(dir, "nested")
	write(t, filepath.Join(nested, ".gitignore"), "out/\nscratch.tmp\n")
	write(t, filepath.Join(nested, "tracked.txt"), "ok\n")
	write(t, filepath.Join(nested, "out", "a.o"), "bin\n")
	write(t, filepath.Join(nested, "scratch.tmp"), "tmp\n")
	gitRun(t, nested, "init", "-q")
	gitRun(t, nested, "add", ".gitignore", "tracked.txt")
	gitRun(t, nested, "commit", "-qm", "nested init")

	rNested, err := f.reg.Explain(ctx, api.ExplainArgs{Dir: dir, Path: "nested"})
	if err != nil {
		t.Fatalf("explain folder nested: %v", err)
	}
	if !rNested.Exists || rNested.Class != "source" {
		t.Fatalf("explain folder nested = %+v, want existing source", rNested)
	}
	if !slices.Equal(rNested.MixedChildren, []string{"cache", "local"}) {
		t.Fatalf("explain folder nested MixedChildren = %v, want [cache local]", rNested.MixedChildren)
	}
}
