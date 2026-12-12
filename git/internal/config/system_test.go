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
// with later questions asked at once and after wait, and counts the questions.
func fakeGit(t *testing.T, wait time.Duration, answer func(string) (string, error)) *int {
	t.Helper()
	asked := new(int)
	oldAsk, oldFiles, oldWait, oldBackground := askGit, systemFiles.m, askAgainAfter, background
	askGit = func(name string) (string, error) {
		*asked++
		return answer(name)
	}
	systemFiles.m = map[string]*systemFile{}
	askAgainAfter = wait
	background = func(ask func()) { ask() }
	t.Cleanup(func() { askGit, systemFiles.m, askAgainAfter, background = oldAsk, oldFiles, oldWait, oldBackground })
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
	if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != first || *asked != 2 {
		t.Fatalf("SystemFile once the file went = %q after %d questions; want %q until git answers, after 2", got, *asked, first)
	}
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != second || *asked != 2 {
			t.Fatalf("SystemFile after git answered again = %q after %d questions; want %q after 2", got, *asked, second)
		}
	}
}

// TestSystemFileKeepsAnswerGitCannotRepeat removes the file git named, as an
// upgrade does while it swaps git: a question then fails, and the answer git
// gave stays until git answers again.
func TestSystemFileKeepsAnswerGitCannotRepeat(t *testing.T) {
	path := file(t, "gitconfig", "")
	fail := false
	asked := fakeGit(t, 0, func(string) (string, error) {
		if fail {
			return "", errors.New("no git")
		}
		return path, nil
	})
	SystemFile("GIT_CONFIG_SYSTEM", "fallback")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fail = true
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != path {
			t.Fatalf("SystemFile after a failed question = %q; want %q", got, path)
		}
	}
	if *asked != 3 {
		t.Errorf("git asked %d times; want each call to ask again while the file is gone", *asked)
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
