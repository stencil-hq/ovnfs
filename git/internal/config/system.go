package config

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/stencil-hq/ovnfs/git/internal/proc"
)

// systemFiles remembers, per git var name, where the git on PATH keeps that
// system-wide file.
var systemFiles = struct {
	sync.Mutex
	m map[string]systemFile
}{m: map[string]systemFile{}}

type systemFile struct {
	path    string
	existed bool
}

// askGit answers SystemFile's question; tests replace it.
var askGit = gitVar

// SystemFile returns where git keeps a system-wide file, name being git var's
// GIT_CONFIG_SYSTEM or GIT_ATTR_SYSTEM. The location depends on the prefix git
// was installed to (Homebrew's /opt/homebrew/etc, Git for Windows'
// <install>\etc), so it asks the git on PATH, once per process, and again only
// when a file git named has gone since, as after git moved. Without git, or
// with one older than 2.42, it is fallback.
func SystemFile(name, fallback string) string {
	systemFiles.Lock()
	defer systemFiles.Unlock()
	if f, ok := systemFiles.m[name]; ok && (!f.existed || exists(f.path)) {
		return f.path
	}
	path, err := askGit(name)
	if err != nil || path == "" {
		path = fallback
	}
	systemFiles.m[name] = systemFile{path: path, existed: exists(path)}
	return path
}

// systemConfig is the system-wide config file when GIT_CONFIG_SYSTEM does not
// name one.
func systemConfig() string {
	fallback := "/etc/gitconfig"
	if runtime.GOOS == "windows" {
		fallback = ""
	}
	return SystemFile("GIT_CONFIG_SYSTEM", fallback)
}

func exists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// gitVar runs `git var name` with no GIT_ variables, so the answer is git's
// built-in location rather than what GIT_CONFIG_SYSTEM or a NOSYSTEM variable
// says for this process. It runs in git's own directory, outside any
// repository or ovnfs mount.
func gitVar(name string) (string, error) {
	program, err := exec.LookPath("git")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "var", name)
	cmd.Dir = filepath.Dir(program)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(v), "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	proc.Prepare(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}
