// Package gitsys locates the system-wide files of the git on PATH: its
// gitconfig and gitattributes, which git reads below its install prefix.
package gitsys

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ConfigFile is the system gitconfig of the Git for Windows install PATH
// leads to, <install>\etc\gitconfig; "" when no install is found.
func ConfigFile(env func(string) (string, bool)) string {
	if etc := etcDir(env); etc != "" {
		return filepath.Join(etc, "gitconfig")
	}
	return ""
}

// AttributesFile is the system gitattributes file beside ConfigFile; "" when
// no install is found.
func AttributesFile(env func(string) (string, bool)) string {
	if etc := etcDir(env); etc != "" {
		return filepath.Join(etc, "gitattributes")
	}
	return ""
}

// found remembers the last install found, by the PATH it was found on.
var found struct {
	sync.Mutex
	path, etc string
}

// etcDir is the etc directory of the git.exe the first absolute PATH entry
// holding one starts (see etcOf). "" when there is none or its layout is not
// one git's runtime prefix recognizes, which is looked for again next time.
func etcDir(env func(string) (string, bool)) string {
	path, _ := env("PATH")
	found.Lock()
	defer found.Unlock()
	if found.etc != "" && found.path == path {
		return found.etc
	}
	etc := ""
	for _, d := range filepath.SplitList(path) {
		// exec.LookPath refuses relative entries too.
		if !filepath.IsAbs(d) {
			continue
		}
		exe := filepath.Join(d, "git.exe")
		if info, err := os.Stat(exe); err != nil || !info.Mode().IsRegular() {
			continue
		}
		etc = etcOf(target(exe))
		break
	}
	found.path, found.etc = path, etc
	return etc
}

// target is the git exe starts: the program a scoop shim (exe beside a .shim
// file) names, else the file a symlink resolves to, else exe itself.
func target(exe string) string {
	if data, err := os.ReadFile(strings.TrimSuffix(exe, filepath.Ext(exe)) + ".shim"); err == nil {
		if p := shimPath(string(data)); p != "" {
			return p
		}
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		return p
	}
	return exe
}

// shimPath reads the target of a scoop shim, its `path = "<exe>"` line.
func shimPath(shim string) string {
	for line := range strings.Lines(shim) {
		if key, value, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "path" {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}

// etcOf finds the etc directory as git's RUNTIME_PREFIX does: the prefix is
// the executable's directory without bin or libexec\git-core, and Git for
// Windows, built in an MSYS2 environment prefix (mingw64 and the like), keeps
// etc in the install root above it (ETC_GITCONFIG = ../etc/gitconfig); so does
// MSYS2's own git, whose prefix is usr. cmd\git.exe, the launcher the
// installer puts on PATH, sits in the install root. "" for any other layout,
// where git falls back to a compiled-in prefix this cannot know.
func etcOf(exe string) string {
	dir := filepath.Dir(exe)
	var prefix string
	switch base := strings.ToLower(filepath.Base(dir)); {
	case base == "cmd":
		return filepath.Join(filepath.Dir(dir), "etc")
	case base == "bin":
		prefix = filepath.Dir(dir)
	case base == "git-core" && strings.EqualFold(filepath.Base(filepath.Dir(dir)), "libexec"):
		prefix = filepath.Dir(filepath.Dir(dir))
	default:
		return ""
	}
	switch strings.ToLower(filepath.Base(prefix)) {
	case "mingw64", "mingw32", "clangarm64", "clang64", "clang32", "ucrt64", "usr":
		prefix = filepath.Dir(prefix)
	}
	return filepath.Join(prefix, "etc")
}
