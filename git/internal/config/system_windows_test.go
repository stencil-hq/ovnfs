package config

import (
	"os/exec"
	"testing"
)

// TestInstalledSystemConfigMatchesGit reads the installed Git for Windows'
// system file as git does, the one that sets core.autocrlf by default.
func TestInstalledSystemConfigMatchesGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	out, err := exec.Command("git", "config", "--system", "--list", "--name-only").Output()
	if err != nil || len(out) == 0 {
		t.Skip("installed git has no system config")
	}
	o := newOracle(t)
	r := o.initRepo("repo")
	o.compareRepo(t, r, o.with(map[string]string{"-GIT_CONFIG_NOSYSTEM": ""}))
}
