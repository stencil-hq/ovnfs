package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/colorprofile"
	"github.com/stencil-hq/ovnfs/admin"
	"github.com/stencil-hq/ovnfs/api"
)

// TestPrintStatusVersions checks version reporting and actionable warnings without
// mistaking older clients, legacy daemons or development builds for stale daemons.
func TestPrintStatusVersions(t *testing.T) {
	for _, tt := range []struct {
		name           string
		client, daemon string
		warn           bool
	}{
		{name: "same release", client: "v0.6.0", daemon: "v0.6.0"},
		{name: "older daemon", client: "v0.6.1", daemon: "v0.6.0", warn: true},
		{name: "older client", client: "v0.6.0", daemon: "v0.6.1", warn: true},
		{name: "legacy daemon", client: "v0.6.1"},
		{name: "development daemon", client: "v0.6.1", daemon: "(devel)"},
		{name: "development client", client: "(devel)", daemon: "v0.6.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := api.Status{BuildVersion: tt.daemon, Proto: "nfs", Port: 2049}
			var out, warnings bytes.Buffer
			printStatus(&out, &warnings, &st, tt.client)
			daemon := tt.daemon
			if daemon == "" {
				daemon = "unknown"
			}
			if !hasRow(out.String(), "daemon", daemon) || !hasRow(out.String(), "client", tt.client) {
				t.Fatalf("missing process versions:\n%s", &out)
			}
			if strings.Contains(out.String(), "ovnfs restart") {
				t.Fatalf("warning mixed into status output:\n%s", &out)
			}
			if !tt.warn {
				if warnings.Len() != 0 {
					t.Fatalf("unwarranted version warning: %s", &warnings)
				}
				return
			}
			for _, detail := range []string{tt.client, tt.daemon, "ovnfs restart", "--state", "--mount"} {
				if !strings.Contains(warnings.String(), detail) {
					t.Errorf("warning omits %q: %s", detail, &warnings)
				}
			}
		})
	}
}

func TestPrintOrphanMountWarning(t *testing.T) {
	var buf bytes.Buffer
	printOrphanMountWarning(&buf, nil)
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning for no orphans: %q", buf.String())
	}

	printOrphanMountWarning(&buf, []orphanMount{
		{Path: "/mnt/stale", Reason: "orphaned mount under mount root"},
	})
	if !strings.Contains(buf.String(), "warning:") ||
		!strings.Contains(buf.String(), "1 orphaned or stale mount detected") ||
		!strings.Contains(buf.String(), "/mnt/stale") {
		t.Fatalf("singular warning malformed: %q", buf.String())
	}

	buf.Reset()
	many := make([]orphanMount, 7)
	for i := range many {
		many[i] = orphanMount{Path: "/mnt/sub", Reason: "orphaned mount under mount root"}
	}
	printOrphanMountWarning(&buf, many)
	if !strings.Contains(buf.String(), "7 orphaned or stale mounts detected") ||
		!strings.Contains(buf.String(), "(+2 more)") {
		t.Fatalf("truncated plural warning malformed: %q", buf.String())
	}
}

func TestStatusAbsPath(t *testing.T) {
	if got := statusAbsPath(""); got != "" {
		t.Fatalf("statusAbsPath(\"\") = %q, want empty", got)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	got := statusAbsPath("./checkouts")
	want, err := filepath.Abs("./checkouts")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(got) || got != want {
		t.Fatalf("statusAbsPath(\"./checkouts\") = %q, want %q", got, want)
	}
}

func TestStatusIdleStateDoesNotWarnOnLiveDefaultMount(t *testing.T) {
	// Short root path so the Unix admin socket stays within sun_path limits.
	root, err := os.MkdirTemp("", "ovnfs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })

	defState := filepath.Join(root, "def-state")
	idleState := filepath.Join(root, "idle-state")
	defMount := filepath.Join(root, "checkouts")
	customMount := filepath.Join(root, "other-checkouts")
	for _, dir := range []string{defState, idleState} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	listener, err := admin.Listen(socketPath(defState))
	if err != nil {
		t.Fatal(err)
	}
	listenerClosed := false
	closeListener := func() {
		if !listenerClosed {
			listenerClosed = true
			listener.Close()
		}
	}
	t.Cleanup(closeListener)

	savedDefState, savedDefMount := defaultState, defaultMount
	savedOut, savedErr := stdout, stderr
	savedFinder := statusFindOrphanMounts
	defaultState, defaultMount = defState, defMount
	t.Cleanup(func() {
		defaultState, defaultMount = savedDefState, savedDefMount
		stdout, stderr = savedOut, savedErr
		statusFindOrphanMounts = savedFinder
	})

	var finderCalls int
	statusFindOrphanMounts = func(mountRoot, _ string, daemonRunning bool) []orphanMount {
		finderCalls++
		if daemonRunning {
			return nil
		}
		// Simulate a healthy Linux FUSE/NFS/CIFS or macOS SMB/TCP-NFS mount
		// that does not encode a state socket path in its source.
		return []orphanMount{{
			Path:   mountRoot,
			Reason: "stale mount left mounted while daemon is not running",
		}}
	}

	runStatus := func(state, mount string) (outStr, errStr string, calls int) {
		var outBuf, errBuf bytes.Buffer
		stdout = &colorprofile.Writer{Forward: &outBuf, Profile: colorprofile.ASCII}
		stderr = &colorprofile.Writer{Forward: &errBuf, Profile: colorprofile.ASCII}
		finderCalls = 0
		err := (&statusCmd{}).Run(&cli{state: state, mount: mount})
		var code exitCode
		if !errors.As(err, &code) || code != 1 {
			t.Fatalf("statusCmd.Run(%q, %q) err = %v, want exitCode(1)", state, mount, err)
		}
		return outBuf.String(), errBuf.String(), finderCalls
	}

	// Idle --state targeting defaultMount while default daemon is live must NOT warn.
	outStr, errStr, calls := runStatus(idleState, defMount)
	if !strings.Contains(outStr, "not running") {
		t.Fatalf("stdout = %q, want not running", outStr)
	}
	if calls != 0 || errStr != "" {
		t.Fatalf("idle --state on live default mount falsely warned: calls=%d stderr=%q", calls, errStr)
	}

	// Relative paths resolving to idleState and defaultMount must also skip warning.
	t.Chdir(root)
	_, errStr, calls = runStatus("./idle-state", "./checkouts")
	if calls != 0 || errStr != "" {
		t.Fatalf("relative idle --state on live default mount falsely warned: calls=%d stderr=%q", calls, errStr)
	}

	// Idle --state targeting a custom mount still warns about stale mounts there.
	_, errStr, calls = runStatus(idleState, customMount)
	if calls != 1 || !strings.Contains(errStr, "warning:") || !strings.Contains(errStr, customMount) {
		t.Fatalf("idle --state on custom mount failed to warn: calls=%d stderr=%q", calls, errStr)
	}

	// Once the default daemon is stopped, both idle --state and default status warn.
	closeListener()
	for _, tc := range []struct {
		name  string
		state string
	}{
		{name: "idle state with stopped default", state: idleState},
		{name: "default state stopped", state: defState},
	} {
		_, errStr, calls = runStatus(tc.state, defMount)
		if calls != 1 || !strings.Contains(errStr, "warning:") || !strings.Contains(errStr, defMount) {
			t.Fatalf("%s failed to warn: calls=%d stderr=%q", tc.name, calls, errStr)
		}
	}
}
