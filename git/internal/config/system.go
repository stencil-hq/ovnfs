package config

import (
	"context"
	"errors"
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
	fallback string
	answered bool // git answered: path is the file it named, or fallback when it knows none
	existed  bool // path existed when git answered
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
// answer; later calls return the answer kept. A git older than 2.42 answers
// that it knows no such file: that is fallback, for good. Without an answer
// (no git, git failed) it is fallback too, and a call a minute later asks
// again in the background, as it does once the file git named has gone (git
// moved), returning what it has until the new answer arrives.
func SystemFile(name, fallback string) string {
	systemFiles.Lock()
	f := systemFiles.m[name]
	if f == nil {
		defer systemFiles.Unlock()
		f = &systemFile{path: fallback, fallback: fallback}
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

// learn takes git's answer, "" when git knows no such file, or its failure to
// answer. The caller holds systemFiles.
func (f *systemFile) learn(path string, err error) {
	f.askedAt = time.Now()
	if err != nil {
		f.path, f.answered = f.fallback, false
		return
	}
	if path == "" {
		path = f.fallback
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
// says for this process; "" when git knows no such variable (before 2.42). It
// gives up after 10 seconds, finding git on PATH included: a PATH entry inside
// a mount the daemon has yet to serve again would wait on the daemon itself.
func gitVar(name string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type answer struct {
		path string
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		path, err := runGitVar(ctx, name)
		done <- answer{path, err}
	}()
	select {
	case a := <-done:
		return a.path, a.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// runGitVar runs git var in git's own directory, away from the caller's
// repository. On macOS /usr/bin/git is a shim that opens a dialog offering to
// install the developer tools when they are missing, so it is not asked.
func runGitVar(ctx context.Context, name string) (string, error) {
	program, err := exec.LookPath("git")
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" && program == "/usr/bin/git" {
		return "", exec.ErrNotFound
	}
	cmd := exec.CommandContext(ctx, program, "var", name)
	cmd.Dir = filepath.Dir(program)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(v), "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	proc.Prepare(cmd)
	out, err := cmd.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 129 {
		return "", nil // usage: git var predates name
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}
