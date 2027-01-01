//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// mountCommandWait bounds each native inspection, mount or unmount command.
const mountCommandWait = 5 * time.Second

// canonicalSystemBins returns the standard absolute paths for system mount
// utilities on the current OS so non-login shells, launchd, and CI agents that
// omit /sbin or /usr/sbin from PATH still resolve them when LookPath fails.
func canonicalSystemBins(name string) []string {
	switch runtime.GOOS {
	case "darwin":
		switch name {
		case "mount_nfs":
			return []string{"/sbin/mount_nfs"}
		case "mount_smbfs":
			return []string{"/sbin/mount_smbfs"}
		case "mount":
			return []string{"/sbin/mount"}
		case "umount":
			return []string{"/sbin/umount"}
		case "nfsstat":
			return []string{"/usr/bin/nfsstat"}
		}
	case "linux":
		switch name {
		case "mount":
			return []string{"/bin/mount", "/usr/bin/mount"}
		case "umount":
			return []string{"/bin/umount", "/usr/bin/umount"}
		}
	}
	return nil
}

// isExecutableFile reports whether path exists (following symlinks) as a
// regular file with at least one execute permission bit set.
func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// resolveSystemBin resolves a system binary via PATH first (preserving shims
// such as bench.sh's sudo wrappers on Linux and test fakes on PATH), falling
// back to canonical absolute system paths when PATH lookup fails. Explicit
// paths containing a separator are returned unchanged.
func resolveSystemBin(name string) string {
	if name == "" || strings.ContainsRune(name, filepath.Separator) {
		return name
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, p := range canonicalSystemBins(name) {
		if isExecutableFile(p) {
			return p
		}
	}
	return name
}

// hungCommand is a command still running at its deadline. A kernel wait can
// keep it alive even after SIGKILL.
type hungCommand struct {
	name string
	pid  int
	err  error
}

func (h *hungCommand) Error() string { return h.name + ": " + h.err.Error() }
func (h *hungCommand) Unwrap() error { return h.err }

// mountOutput bounds even an unkillable kernel wait: the child is killed and
// reaped asynchronously, never holding up the caller after its deadline.
// Stdout and stderr are captured separately so stderr warnings (such as
// nfsstat warnx for unrelated mounts) never corrupt stdout on exit 0.
func mountOutput(ctx context.Context, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, mountCommandWait)
	defer cancel()
	type result struct {
		stdout []byte
		stderr []byte
		err    error
	}
	done := make(chan result, 1)
	var pid atomic.Int64
	go func() {
		// Resolve PATH here too: it can contain a stalled mount.
		cmd := exec.CommandContext(ctx, resolveSystemBin(args[0]), args[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		cmd.WaitDelay = 100 * time.Millisecond
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Start()
		if err == nil {
			pid.Store(int64(cmd.Process.Pid))
			err = cmd.Wait()
		}
		done <- result{stdout.Bytes(), stderr.Bytes(), err}
	}()
	select {
	case <-ctx.Done():
		return nil, &hungCommand{filepath.Base(args[0]), int(pid.Load()), ctx.Err()}
	case r := <-done:
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(args[0]), ctx.Err())
		}
		if r.err != nil {
			diag := bytes.TrimSpace(r.stderr)
			if len(diag) == 0 {
				diag = bytes.TrimSpace(r.stdout)
			}
			return r.stdout, fmt.Errorf("%s: %w: %s", filepath.Base(args[0]), r.err, diag)
		}
		return r.stdout, nil
	}
}
