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
	m map[string]*systemFile
}{m: map[string]*systemFile{}}

type systemFile struct {
	path     string
	answered bool // git named path; else path is the fallback
	existed  bool // path existed when git named it
	asking   bool
	askedAt  time.Time
}

// askGit answers SystemFile's question; tests replace it.
var askGit = gitVar

// askAgainAfter spaces out the questions after a failed or outdated answer.
var askAgainAfter = time.Minute

// background runs a later question; tests run it at once.
var background = func(ask func()) { go ask() }

// SystemFile returns where git keeps a system-wide file, name being git var's
// GIT_CONFIG_SYSTEM or GIT_ATTR_SYSTEM. The location depends on the prefix git
// was installed to (Homebrew's /opt/homebrew/etc, Git for Windows'
// <install>\etc), so the first call asks the git on PATH and waits for the
// answer; later calls return the answer kept. Without git, or with one older
// than 2.42, it is fallback. A minute after git failed to answer, or after the
// file it named has gone (git moved), a call asks again in the background and
// keeps returning the old answer until the new one arrives; a failure keeps it.
func SystemFile(name, fallback string) string {
	systemFiles.Lock()
	f := systemFiles.m[name]
	if f == nil {
		defer systemFiles.Unlock()
		f = &systemFile{path: fallback}
		systemFiles.m[name] = f
		f.learn(askGit(name))
		return f.path
	}
	path, ask := f.path, askGit
	again := !f.asking && time.Since(f.askedAt) >= askAgainAfter && (!f.answered || f.existed && !exists(path))
	f.asking = f.asking || again
	systemFiles.Unlock()
	if again {
		background(func() {
			answer, err := ask(name)
			systemFiles.Lock()
			defer systemFiles.Unlock()
			f.asking = false
			f.learn(answer, err)
		})
	}
	return path
}

// learn takes git's answer, if it gave one. The caller holds systemFiles.
func (f *systemFile) learn(path string, err error) {
	f.askedAt = time.Now()
	if err != nil || path == "" {
		return
	}
	f.path, f.answered, f.existed = path, true, exists(path)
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

// SystemAttributes is the system-wide gitattributes file.
func SystemAttributes() string {
	return SystemFile("GIT_ATTR_SYSTEM", "/etc/gitattributes")
}

// FindSystemFiles asks git for both system files now, so that later calls
// return at once.
func FindSystemFiles() {
	systemConfig()
	SystemAttributes()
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
// says for this process. It runs in git's own directory, away from the
// caller's repository and any ovnfs mount. On macOS /usr/bin/git is a shim
// that asks to install the developer tools when they are missing, and the
// Apple git behind it predates git var's answer, so it is not asked.
func gitVar(name string) (string, error) {
	program, err := exec.LookPath("git")
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" && program == "/usr/bin/git" {
		return "", exec.ErrNotFound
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
