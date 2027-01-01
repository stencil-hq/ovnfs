//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMountCommandDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := mountOutput(ctx, []string{"/bin/sh", "-c", `trap '' TERM; sleep 30 & wait`})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hung mount command: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("deadline waited for the child: %s", elapsed)
	}
	var hung *hungCommand
	if !errors.As(err, &hung) || hung.pid <= 0 || err.Error() != "sh: context deadline exceeded" {
		t.Fatalf("deadline error lost the child pid: %v", err)
	}
}

func TestMountCommandFailure(t *testing.T) {
	_, err := mountOutput(t.Context(), []string{"/bin/sh", "-c", "echo 'resource busy' >&2; exit 7"})
	if err == nil || !strings.Contains(err.Error(), "resource busy") || !strings.Contains(err.Error(), "exit status 7") {
		t.Fatalf("lost mount failure diagnostic: %v", err)
	}
}

func TestMountOutputSeparatesStderrFromStdout(t *testing.T) {
	out, err := mountOutput(t.Context(), []string{
		"/bin/sh", "-c",
		`echo 'nfsstat: warnx: stale unrelated mount' >&2; printf '{"127.0.0.1:/":{"Mount Point":"/mnt"}}'`,
	})
	if err != nil {
		t.Fatalf("mountOutput failed on exit 0 with stderr warning: %v", err)
	}
	if strings.Contains(string(out), "warnx") {
		t.Fatalf("stderr warning leaked into stdout: %q", string(out))
	}
	entries, err := parseNFSMountReports(out)
	if err != nil {
		t.Fatalf("parseNFSMountReports failed on stdout: %v (raw=%q)", err, string(out))
	}
	if len(entries) != 1 || entries[0].Report.Mount != "/mnt" {
		t.Fatalf("unexpected parsed entries: %+v", entries)
	}
}

func TestResolveSystemBinPATHShimAndEmptyPATHFallback(t *testing.T) {
	// A shim prepended to PATH (like bench.sh's sudo wrappers or test fakes)
	// must take precedence over canonical system paths.
	shimDir := t.TempDir()
	var shimNames []string
	switch runtime.GOOS {
	case "darwin":
		shimNames = []string{"mount_nfs", "umount"}
	case "linux":
		shimNames = []string{"mount", "umount"}
	}
	for _, name := range shimNames {
		shim := filepath.Join(shimDir, name)
		if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range shimNames {
		want := filepath.Join(shimDir, name)
		if got := resolveSystemBin(name); got != want {
			t.Errorf("resolveSystemBin(%q) with PATH shim = %q, want %q", name, got, want)
		}
	}

	// With empty PATH (non-login shell / launchd / CI omitting /sbin), fall
	// back to canonical absolute system paths.
	t.Setenv("PATH", "")
	switch runtime.GOOS {
	case "darwin":
		for name, want := range map[string]string{
			"mount_nfs":   "/sbin/mount_nfs",
			"mount_smbfs": "/sbin/mount_smbfs",
			"mount":       "/sbin/mount",
			"umount":      "/sbin/umount",
			"nfsstat":     "/usr/bin/nfsstat",
		} {
			if got := resolveSystemBin(name); got != want {
				t.Errorf("resolveSystemBin(%q) with empty PATH = %q, want %q", name, got, want)
			}
		}
		// Production nfsstat calls use nfsstatBin directly and never walk PATH.
		if !filepath.IsAbs(nfsstatBin) || resolveSystemBin(nfsstatBin) != nfsstatBin {
			t.Fatalf("nfsstatBin = %q, resolveSystemBin = %q; want unchanged absolute path", nfsstatBin, resolveSystemBin(nfsstatBin))
		}
		if _, err := mountOutput(t.Context(), []string{nfsstatBin, "-f", "JSON", "-m"}); err != nil {
			t.Fatalf("mountOutput(%s) with empty PATH failed: %v", nfsstatBin, err)
		}
	case "linux":
		for _, name := range []string{"mount", "umount"} {
			got := resolveSystemBin(name)
			if !filepath.IsAbs(got) {
				t.Errorf("resolveSystemBin(%q) with empty PATH = %q, want absolute path", name, got)
			}
		}
	}
}

func TestResolveSystemBinExplicitPathAndLookPath(t *testing.T) {
	dir := t.TempDir()
	pathDir := t.TempDir()
	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonExec := filepath.Join(dir, "nonexec")
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	execBin := filepath.Join(dir, "execbin")
	if err := os.WriteFile(execBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pathBin := filepath.Join(pathDir, "customtool")
	if err := os.WriteFile(pathBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	decoyNfsstat := filepath.Join(pathDir, "nfsstat")
	if err := os.WriteFile(decoyNfsstat, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// isExecutableFile rejects missing paths, directories, and non-executable files.
	if isExecutableFile(filepath.Join(dir, "missing")) {
		t.Error("missing path reported as executable")
	}
	if isExecutableFile(subDir) {
		t.Error("directory reported as executable")
	}
	if isExecutableFile(nonExec) {
		t.Error("non-executable file reported as executable")
	}
	if !isExecutableFile(execBin) {
		t.Error("executable file rejected")
	}

	t.Setenv("PATH", "")

	// Empty name and explicit paths are preserved unchanged.
	if got := resolveSystemBin(""); got != "" {
		t.Fatalf("empty name rewritten: %q", got)
	}
	if got := resolveSystemBin("/explicit/path/tool"); got != "/explicit/path/tool" {
		t.Fatalf("explicit path rewritten: %q", got)
	}

	// Unknown binary with empty PATH returns its bare name.
	if got := resolveSystemBin("ovnfs-nonexistent-bin"); got != "ovnfs-nonexistent-bin" {
		t.Fatalf("missing binary = %q, want bare name", got)
	}

	// PATH lookup resolves bare names, while explicit paths bypass PATH completely
	// (preserving stalled-PATH immunity for nfsstatBin).
	t.Setenv("PATH", pathDir)
	if got := resolveSystemBin("customtool"); got != pathBin {
		t.Fatalf("PATH lookup = %q, want %q", got, pathBin)
	}
	if got := resolveSystemBin(nfsstatBin); got != nfsstatBin {
		t.Fatalf("explicit nfsstatBin walked PATH: got %q, want %q", got, nfsstatBin)
	}
}
