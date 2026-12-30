package checkout

import (
	"path/filepath"
	"testing"

	"github.com/stencil-hq/ovnfs/rules"
)

// TestWatchSkipNestedFolders checks which directories the folder watcher
// leaves out: the inside of a cache root, not the root, and nothing on the way
// to another watched folder below it, where that folder's own rule decides;
// before a folder has a base, the inside of its node_modules directories.
func TestWatchSkipNestedFolders(t *testing.T) {
	outer := filepath.FromSlash("/w/mono")
	inner := filepath.Join(outer, ".claude", "worktrees", "dev")
	r := &Registry{skips: map[string][]map[string]rules.Class{
		outer: {{"node_modules": rules.Cache, ".claude/worktrees": rules.Cache, ".venv": rules.Hidden}},
		inner: nil,
	}}
	for _, c := range []struct {
		rel  string
		skip bool
	}{
		{"src", false},
		{"node_modules", false},
		{"node_modules/pkg", true},
		{".venv", true},
		{".claude/worktrees", false},
		{".claude/worktrees/other", true},
		{".claude/worktrees/other/node_modules", true},
		{".claude/worktrees/dev", false},
		{".claude/worktrees/dev/src", false},
		{".claude/worktrees/dev/node_modules", false},
		{".claude/worktrees/dev/node_modules/pkg", true},
		{".claude/worktrees/dev/node_modules/pkg/lib", true},
	} {
		if got := r.watchSkip(filepath.Join(outer, filepath.FromSlash(c.rel))); got != c.skip {
			t.Errorf("watchSkip(%s) = %v, want %v", c.rel, got, c.skip)
		}
	}
	// Once a base is on the inner folder its roots decide there.
	r.skips[inner] = []map[string]rules.Class{{"build": rules.Cache}}
	for _, c := range []struct {
		rel  string
		skip bool
	}{
		{".claude/worktrees/dev/build/x", true},
		{".claude/worktrees/dev/node_modules/pkg", false},
	} {
		if got := r.watchSkip(filepath.Join(outer, filepath.FromSlash(c.rel))); got != c.skip {
			t.Errorf("with a base on the inner folder, watchSkip(%s) = %v, want %v", c.rel, got, c.skip)
		}
	}
	// Two bases on one folder must both skip.
	r.skips[outer] = append(r.skips[outer], map[string]rules.Class{"node_modules": rules.Source})
	if r.watchSkip(filepath.Join(outer, "node_modules", "pkg")) {
		t.Error("a directory one base on the folder reads as source was skipped")
	}
}
