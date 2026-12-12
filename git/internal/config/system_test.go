package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// fakeGit makes SystemFile ask answer instead of git, from an empty cache, and
// counts the questions.
func fakeGit(t *testing.T, answer func(string) (string, error)) *int {
	t.Helper()
	asked := new(int)
	oldAsk, oldFiles := askGit, systemFiles.m
	askGit = func(name string) (string, error) {
		*asked++
		return answer(name)
	}
	systemFiles.m = map[string]systemFile{}
	t.Cleanup(func() { askGit, systemFiles.m = oldAsk, oldFiles })
	return asked
}

// TestLoadReadsGitsSystemFile loads with neither GIT_CONFIG_SYSTEM nor
// GIT_CONFIG_NOSYSTEM set, as on a stock Git for Windows install whose
// installer set core.autocrlf in <install>\etc\gitconfig.
func TestLoadReadsGitsSystemFile(t *testing.T) {
	system := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(system, []byte("[core]\n\tautocrlf = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeGit(t, func(string) (string, error) { return system, nil })
	cfg, err := Load(Options{LookupEnv: lookup(map[string]string{"GIT_CONFIG_GLOBAL": ""})})
	if err != nil {
		t.Fatal(err)
	}
	if on, set, err := cfg.Bool("core.autocrlf"); !on || !set || err != nil {
		t.Errorf("core.autocrlf = %v, %v, %v; want true from %s", on, set, err, system)
	}
}

func TestSystemFileAsksAgainOnlyWhenTheFileWent(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	if err := os.WriteFile(first, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	answer := first
	asked := fakeGit(t, func(string) (string, error) { return answer, nil })
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != first || *asked != 1 {
			t.Fatalf("SystemFile = %q after %d questions; want %q after 1", got, *asked, first)
		}
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	answer = second
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != second || *asked != 2 {
			t.Fatalf("SystemFile after the file went = %q after %d questions; want %q after 2", got, *asked, second)
		}
	}
	if got := SystemFile("GIT_ATTR_SYSTEM", "fallback"); got != second || *asked != 3 {
		t.Errorf("SystemFile(GIT_ATTR_SYSTEM) = %q after %d questions; want its own question", got, *asked)
	}
}

func TestSystemFileFallsBackWithoutGit(t *testing.T) {
	asked := fakeGit(t, func(string) (string, error) { return "", errors.New("no git") })
	for range 2 {
		if got := SystemFile("GIT_CONFIG_SYSTEM", "fallback"); got != "fallback" || *asked != 1 {
			t.Fatalf("SystemFile = %q after %d questions; want the fallback after 1", got, *asked)
		}
	}
}

// TestGitVarIgnoresEnvironment asks the real git with GIT_CONFIG_SYSTEM and
// GIT_CONFIG_NOSYSTEM set: the answer is still git's built-in file.
func TestGitVarIgnoresEnvironment(t *testing.T) {
	builtIn, err := gitVar("GIT_CONFIG_SYSTEM")
	if err != nil {
		t.Skipf("no git 2.42 or later: %v", err)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "elsewhere"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if got, err := gitVar("GIT_CONFIG_SYSTEM"); got != builtIn || builtIn == "" || err != nil {
		t.Errorf("git var GIT_CONFIG_SYSTEM = %q, %v; want %q", got, err, builtIn)
	}
}
