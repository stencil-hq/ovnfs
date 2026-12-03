package source

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"github.com/stencil-hq/ovnfs/git"
)

// externalModules holds, below the root's private git directory, those of nested
// repositories whose .git leads outside the folder. No submodule is absorbed there.
const externalModules = "modules/.ovnfs-nested/"

// externalModule is Repo.Module for the repository at root-relative path p when its
// .git leads outside the folder. The path is hashed, so every name has one length
// and no two nest or differ only by case.
func externalModule(p string) string {
	sum := sha256.Sum256([]byte(p))
	return externalModules + hex.EncodeToString(sum[:])
}

// external reports whether the .git of root-relative directory p is a gitfile or a
// symlink that, copied into a checkout, would lead git there to a directory the
// checkout does not own: the folder's, or one outside it. A .git directory is the
// checkout's own copy, and so is a git directory that a relative gitfile names
// inside the folder, unless it lies in the root's .git, which checkouts replace, or
// keeps its refs elsewhere, as a linked work tree does.
func (d *Domains) external(p string) bool {
	dir := filepath.Join(d.root, filepath.FromSlash(p))
	name := filepath.Join(dir, ".git")
	info, err := os.Lstat(name)
	if err != nil || info.IsDir() {
		return false
	}
	var target string
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		if target, err = os.Readlink(name); err != nil {
			return true
		}
	case info.Mode().IsRegular():
		content, err := os.ReadFile(name)
		if err != nil {
			return true
		}
		var ok bool
		if target, ok = git.ParseGitfile(content); !ok {
			return false // names no directory, so git finds none through it
		}
	default:
		return false
	}
	if filepath.IsAbs(target) {
		return true
	}
	target = filepath.Join(dir, target)
	rel, err := filepath.Rel(d.root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
		return true
	}
	if _, err := os.Lstat(filepath.Join(target, "commondir")); err == nil {
		return true
	}
	// A symlink on the way could lead out of the folder.
	root, err := filepath.EvalSymlinks(d.root)
	if err != nil {
		return true
	}
	real, err := filepath.EvalSymlinks(target)
	return err != nil || real != filepath.Join(root, rel)
}
