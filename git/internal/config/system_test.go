package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// fakeGit makes SystemFile ask answer instead of git, from an empty cache,
// with questions answered at once and asked again after wait, and counts the
// questions.
func fakeGit(t *testing.T, wait time.Duration, answer func(string) (string, error)) *int {
	t.Helper()
	asked := new(int)
	oldAsk, oldFiles, oldWait, oldBackground, oldFirst := askGit, systemFiles.m, askAgainAfter, background, firstWait
	askGit = func(name string) (string, error) {
		*asked++
		return answer(name)
	}
	systemFiles.m = map[string]*systemFile{}
	askAgainAfter = wait
	background = func(ask func()) { ask() }
	t.Cleanup(func() {
		askGit, systemFiles.m, askAgainAfter, background, firstWait = oldAsk, oldFiles, oldWait, oldBackground, oldFirst
	})
	return asked
}

func file(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadReadsGitsSystemFile loads as on a stock Git for Windows install,
// whose installer set core.autocrlf in <install>\etc\gitconfig.
func TestLoadReadsGitsSystemFile(t *testing.T) {
	system := file(t, "gitconfig", "[core]\n\tautocrlf = true\n")
	for _, tc := range []struct {
		name     string
		env      map[string]string
		want     bool
		wantAsks int
	}{
		{"neither variable", map[string]string{}, true, 1},
		{"GIT_CONFIG_SYSTEM", map[string]string{"GIT_CONFIG_SYSTEM": ""}, false, 0},
		{"GIT_CONFIG_NOSYSTEM", map[string]string{"GIT_CONFIG_NOSYSTEM": "1"}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := fakeGit(t, time.Hour, func(string) (string, error) { return system, nil })
			tc.env["GIT_CONFIG_GLOBAL"] = ""
			cfg, err := Load(Options{LookupEnv: lookup(tc.env)})
			if err != nil {
				t.Fatal(err)
			}
			if on, _, err := cfg.Bool("core.autocrlf"); on != tc.want || err != nil || *asked != tc.wantAsks {
				t.Errorf("core.autocrlf = %v, %v after %d questions; want %v after %d", on, err, *asked, tc.want, tc.wantAsks)
			}
		})
	}
}

func TestSystemFileAsksAgainWhenTheFileWent(t *testing.T) {
	first, second := file(t, "first", ""), file(t, "second", "")
	answer := first
	asked := fakeGit(t, 0, func(string) (string, error) { return answer, nil })
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != first || *asked != 1 {
			t.Fatalf("SystemFile = %q after %d questions; want %q after 1", got, *asked, first)
		}
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	answer = second
	var held []func()
	background = func(ask func()) { held = append(held, ask) }
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != "fallback" || len(held) != 1 {
		t.Fatalf("SystemFile once the file went = %q with %d questions held; want the fallback until git answers, 1 held", got, len(held))
	}
	held[0]()
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != second || *asked != 2 {
			t.Fatalf("SystemFile after git answered again = %q after %d questions; want %q after 2", got, *asked, second)
		}
	}
}

// TestSystemFileFallsBackWhileGitIsGone removes git and the file it named, as
// an uninstall does, or an upgrade while it swaps git: the fallback serves
// until the file is back or git names another.
func TestSystemFileFallsBackWhileGitIsGone(t *testing.T) {
	path := file(t, "gitconfig", "")
	answer, fail := path, false
	asked := fakeGit(t, 0, func(string) (string, error) {
		if fail {
			return "", errors.New("no git")
		}
		return answer, nil
	})
	SystemFile("GIT_CONFIG_SYSTEM", "fallback")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fail = true
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != "fallback" || *asked != 2 {
		t.Errorf("SystemFile once git and its file went = %q after %d questions; want the fallback after 2", got, *asked)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != path || *asked != 2 {
		t.Errorf("SystemFile once the file is back = %q after %d questions; want %q after 2", got, *asked, path)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	answer, fail = file(t, "reinstalled", ""), false
	SystemFile("GIT_CONFIG_SYSTEM", "fallback")
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != answer || *asked != 3 {
		t.Errorf("SystemFile once git names another file = %q after %d questions; want %q after 3", got, *asked, answer)
	}
}

// TestSystemFileWaitsForGitsFirstAnswer answers in a while: the first call
// waits for it.
func TestSystemFileWaitsForGitsFirstAnswer(t *testing.T) {
	path := file(t, "gitconfig", "")
	release := make(chan struct{})
	fakeGit(t, time.Hour, func(string) (string, error) {
		<-release
		return path, nil
	})
	background = func(ask func()) { go ask() }
	time.AfterFunc(10*time.Millisecond, func() { close(release) })
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != path {
		t.Errorf("SystemFile = %q; want %q, git's answer", got, path)
	}
}

// TestSystemFileWaitsBrieflyForGit holds git's first answer past the wait: the
// fallback serves until it arrives.
func TestSystemFileWaitsBrieflyForGit(t *testing.T) {
	path := file(t, "gitconfig", "")
	fakeGit(t, time.Hour, func(string) (string, error) { return path, nil })
	var held []func()
	background = func(ask func()) { held = append(held, ask) }
	firstWait = 50 * time.Millisecond
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != "fallback" || len(held) != 1 {
		t.Fatalf("SystemFile before git answers = %q with %d questions held; want the fallback, 1 held", got, len(held))
	}
	firstWait = 2 * time.Second
	start := time.Now()
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != "fallback" || len(held) != 1 || time.Since(start) >= time.Second {
		t.Fatalf("SystemFile past the first call's wait = %q with %d questions held after %v; want the fallback at once, 1 held", got, len(held), time.Since(start))
	}
	held[0]()
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != path || len(held) != 1 {
		t.Errorf("SystemFile once git answered = %q with %d questions held; want %q, 1 held", got, len(held), path)
	}
}

// TestSystemFileAsksAgainWhenGitNamedTheFallback has git name the fallback
// itself, as a distribution's git names /etc/gitconfig: once that file goes,
// git is asked again.
func TestSystemFileAsksAgainWhenGitNamedTheFallback(t *testing.T) {
	fallback := file(t, "gitconfig", "")
	asked := fakeGit(t, 0, func(string) (string, error) { return fallback, nil })
	SystemFile("GIT_CONFIG_SYSTEM", fallback)
	if err := os.Remove(fallback); err != nil {
		t.Fatal(err)
	}
	SystemFile("GIT_CONFIG_SYSTEM", fallback)
	if *asked != 2 {
		t.Errorf("git asked %d times; want again once its file went", *asked)
	}
}

// TestSystemFileTakesOldGitsAnswer asks a git that predates git var's answer:
// it knows no such file, and is not asked again, even once the fallback goes.
func TestSystemFileTakesOldGitsAnswer(t *testing.T) {
	fallback := file(t, "gitconfig", "")
	asked := fakeGit(t, 0, func(string) (string, error) { return "", nil })
	SystemFile("GIT_CONFIG_SYSTEM", fallback)
	if err := os.Remove(fallback); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", fallback); got != fallback || *asked != 1 {
			t.Fatalf("SystemFile = %q after %d questions; want the fallback after 1", got, *asked)
		}
	}
}

// TestSystemFileAsksOneAtATime holds a background question: calls meanwhile
// return the fallback at once and ask nothing more.
func TestSystemFileAsksOneAtATime(t *testing.T) {
	path := file(t, "gitconfig", "")
	fail := true
	asked := fakeGit(t, time.Hour, func(string) (string, error) {
		if fail {
			return "", errors.New("no git")
		}
		return path, nil
	})
	SystemFile("GIT_CONFIG_SYSTEM", "fallback")
	var held []func()
	background = func(ask func()) { held = append(held, ask) }
	askAgainAfter, fail = 0, false
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != "fallback" || len(held) != 1 || *asked != 1 {
			t.Fatalf("SystemFile while a question waits = %q with %d held after %d questions; want the fallback, 1 held, 1 asked", got, len(held), *asked)
		}
	}
	held[0]()
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != path {
		t.Errorf("SystemFile after the answer = %q; want %q", got, path)
	}
}

// TestGitVarOldGit asks a git that rejects the variable with git's usage exit
// status, as one before 2.42 does.
func TestGitVarOldGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake git is a shell script")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho 'usage: git var (-l | <variable>)' >&2\nexit 129\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if got, err := gitVar("GIT_CONFIG_SYSTEM"); got != "" || err != nil {
		t.Errorf("git var = %q, %v; want no file and no error", got, err)
	}
}

func TestSystemFileAsksAgainAfterFailure(t *testing.T) {
	path := file(t, "gitattributes", "")
	fail := true
	asked := fakeGit(t, time.Hour, func(name string) (string, error) {
		if fail || name != "GIT_ATTR_SYSTEM" {
			return "", errors.New("no git")
		}
		return path, nil
	})
	for range 2 {
		if got := SystemAttributes(); got != "/etc/gitattributes" || *asked != 1 {
			t.Fatalf("SystemAttributes = %q after %d questions; want the fallback after 1 within the hour", got, *asked)
		}
	}
	askAgainAfter = 0
	fail = false
	SystemAttributes()
	if got := SystemAttributes(); got != path || *asked != 2 {
		t.Errorf("SystemAttributes once git answers = %q after %d questions; want %q after 2", got, *asked, path)
	}
}

// TestGitVarIgnoresEnvironment asks the real git with GIT_CONFIG_SYSTEM and
// GIT_CONFIG_NOSYSTEM set: the answer is still git's built-in file.
func TestGitVarIgnoresEnvironment(t *testing.T) {
	program, err := exec.LookPath("git")
	if err != nil || runtime.GOOS == "darwin" && program == "/usr/bin/git" {
		t.Skip("no git to ask")
	}
	version, err := exec.Command(program, "version").Output()
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`git version (\d+)\.(\d+)`).FindSubmatch(version)
	if m == nil {
		t.Fatalf("git version printed %q", version)
	}
	major, _ := strconv.Atoi(string(m[1]))
	minor, _ := strconv.Atoi(string(m[2]))
	if major < 2 || major == 2 && minor < 42 {
		t.Skipf("%s predates git var GIT_CONFIG_SYSTEM", version)
	}
	builtIn, err := gitVar("GIT_CONFIG_SYSTEM")
	if err != nil || !filepath.IsAbs(builtIn) {
		t.Fatalf("git var GIT_CONFIG_SYSTEM = %q, %v; want an absolute path", builtIn, err)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "elsewhere"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if got, err := gitVar("GIT_CONFIG_SYSTEM"); got != builtIn || err != nil {
		t.Errorf("git var GIT_CONFIG_SYSTEM with the variables set = %q, %v; want %q", got, err, builtIn)
	}
}
