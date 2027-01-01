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
	path     string // the file git named, or fallback until it named one
	fallback string
	answered bool // git answered, naming path or knowing no such file
	named    bool // git named path, and it existed then
	asking   bool
	askedAt  time.Time
	first    chan struct{} // closed once the first question ends
	deadline time.Time     // when calls stop waiting for the first answer
}

// askGit answers SystemFile's question; tests replace it.
var askGit = gitVar

// background runs a question; tests replace it.
var background = func(ask func()) { go ask() }

// firstWait bounds how long a call waits for git's first answer;
// askAgainAfter spaces out the questions after a failed or outdated one.
var firstWait, askAgainAfter = 10 * time.Second, time.Minute

// SystemFile returns where git keeps a system-wide file, name being git var's
// GIT_CONFIG_SYSTEM or GIT_ATTR_SYSTEM. The location depends on the prefix git
// was installed to (Homebrew's /opt/homebrew/etc, Git for Windows'
// <install>\etc), so it asks the git on PATH, once: calls wait for that first
// answer until 10 seconds after the first call, and later calls return the
// answer kept. A git older than 2.42 answers that it knows no such file, and
// fallback serves.
// fallback also serves while no git answered (none on PATH, or git failed)
// and while the file git named is gone; a call then asks again in the
// background, a minute or more after the last question, one question at a
// time.
func SystemFile(name, fallback string) string {
	systemFiles.Lock()
	f := systemFiles.m[name]
	if f == nil {
		f = &systemFile{path: fallback, fallback: fallback, asking: true, first: make(chan struct{}), deadline: time.Now().Add(firstWait)}
		systemFiles.m[name] = f
		systemFiles.Unlock()
		f.ask(name)
	} else {
		systemFiles.Unlock()
	}
	select {
	case <-f.first:
	default:
		if wait := time.Until(f.deadline); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-f.first:
			case <-timer.C:
			}
			timer.Stop()
		}
	}

	systemFiles.Lock()
	path, answered, named, askedAt := f.path, f.answered, f.named, f.askedAt
	due := !f.asking && time.Since(askedAt) >= askAgainAfter
	systemFiles.Unlock()
	gone := named && !exists(path)
	if gone {
		path = fallback
	}
	if due && (!answered || gone) {
		systemFiles.Lock()
		// Unless another call asked meanwhile.
		again := !f.asking && f.askedAt.Equal(askedAt)
		f.asking = f.asking || again
		systemFiles.Unlock()
		if again {
			f.ask(name)
		}
	}
	return path
}

// ask asks git in the background, once the caller has set f.asking and
// released systemFiles.
func (f *systemFile) ask(name string) {
	ask := askGit
	background(func() {
		path, err := ask(name)
		named := err == nil && exists(path)
		systemFiles.Lock()
		defer systemFiles.Unlock()
		f.asking = false
		f.askedAt = time.Now()
		if err == nil {
			if path == "" {
				path = f.fallback
			}
			f.path, f.answered, f.named = path, true, named
		}
		select {
		case <-f.first:
		default:
			close(f.first)
		}
	})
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

// FindSystemFiles asks git for both system files now, together, so that
// later calls return at once.
func FindSystemFiles() {
	var wg sync.WaitGroup
	wg.Go(func() { systemConfig() })
	SystemAttributes()
	wg.Wait()
}

func exists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// gitVar runs `git var name` in git's own directory, away from the caller's
// repository, with no GIT_ variables, so the answer is git's built-in location
// rather than what GIT_CONFIG_SYSTEM or a NOSYSTEM variable says for this
// process; "" when git knows no such variable (before 2.42). On macOS
// /usr/bin/git is a shim that opens a dialog offering to install the developer
// tools when they are missing, so it is not asked.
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
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 129 {
		return "", nil // usage: git var predates name
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}
