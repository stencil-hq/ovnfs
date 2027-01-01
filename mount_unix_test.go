//go:build darwin || linux

package main

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestForeignServer keeps a starting daemon off a mount another server holds:
// only a mount dialing its own state's NFS socket or the port it last served
// is its own to reconcile.
func TestForeignServer(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	alias := filepath.Join(root, "alias")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(state, alias); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other")
	for _, tc := range []struct {
		name, server string
		savedPort    int
		foreign      bool
	}{
		{name: "own socket", server: nfsSocket(state)},
		{name: "own socket through an alias", server: nfsSocket(alias)},
		{name: "other state's socket", server: nfsSocket(other), foreign: true},
		{name: "other state's socket while this state served TCP", server: nfsSocket(other), savedPort: 4049, foreign: true},
		{name: "own port", server: "127.0.0.1:4049", savedPort: 4049},
		{name: "other port", server: "127.0.0.1:4050", savedPort: 4049, foreign: true},
		{name: "TCP mount when this state served the socket", server: "127.0.0.1:4049", foreign: true},
		{name: "same port on another host", server: "10.0.0.2:4049", savedPort: 4049, foreign: true},
		{name: "unreadable server", server: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := foreignServer(tc.server, state, tc.savedPort); got != tc.foreign {
				t.Fatalf("foreignServer(%q, %q, %d) = %v, want %v", tc.server, state, tc.savedPort, got, tc.foreign)
			}
		})
	}
}

// TestMountPathResolvesOnlyParent protects restart from inspecting the mount itself.
func TestMountPathResolvesOnlyParent(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "parent")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "mount")
	if err := os.Symlink("unreachable-target", target); err != nil {
		t.Fatal(err)
	}
	if got := mountPath(filepath.Join(alias, "mount")); got != target {
		t.Fatalf("mountPath followed the mount target: got %q, want %q", got, target)
	}
	if mounted(filepath.Join(alias, "mount")) {
		t.Fatal("unmounted target reported as mounted")
	}
}

func TestDetectOrphanMounts(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mnt := filepath.Join(root, "checkouts")
	state := filepath.Join(root, "state")
	otherState := filepath.Join(root, "other-state")
	ownSrc := "<" + nfsSocket(state) + ">:/"
	otherSrc := "<" + nfsSocket(otherState) + ">:/"

	t.Run("healthy active mount", func(t *testing.T) {
		entries := []mountEntry{
			{MountPoint: "/", FSType: "apfs", Source: "/dev/disk3s1"},
			{MountPoint: mnt, FSType: "nfs", Source: ownSrc},
			{MountPoint: filepath.Join(root, "other"), FSType: "nfs", Source: ownSrc},
		}
		reports, err := parseNFSMountReports([]byte(`{
			"` + ownSrc + `": {
				"Mount Point": "` + mnt + `",
				"Status flags": {"Flags": []}
			}
		}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := detectOrphanMounts(mnt, state, true, entries, reports); len(got) != 0 {
			t.Fatalf("healthy mount reported orphans: %+v", got)
		}
	})

	t.Run("nested busy stacked and stale mounts", func(t *testing.T) {
		nested := filepath.Join(mnt, "stale-sub")
		busy := mnt + busySuffix + "20260101T000000Z"
		entries := []mountEntry{
			{MountPoint: mnt, FSType: "nfs", Source: "127.0.0.1:/"},
			{MountPoint: mnt, FSType: "nfs", Source: "127.0.0.1:/"},
			{MountPoint: nested, FSType: "fuse.ovnfs", Source: "ovnfs"},
			{MountPoint: busy, FSType: "smbfs", Source: "//guest@127.0.0.1:4450/ovnfs"},
		}
		reports, err := parseNFSMountReports([]byte(`{
			"127.0.0.1:/": {
				"Mount Point": "` + mnt + `",
				"Status flags": {"Flags": ["not responding"]}
			},
			"127.0.0.1:/": {
				"Mount Point": "` + busy + `",
				"Status flags": {"Flags": []}
			}
		}`))
		if err != nil {
			t.Fatal(err)
		}
		// Stacked mount at mnt is enriched in place with the stale NFS flag -> count is 3, not 4.
		got := detectOrphanMounts(mnt, state, true, entries, reports)
		if len(got) != 3 {
			t.Fatalf("got %d orphans (%+v), want 3 (stacked+stale enriched, nested, busy)", len(got), got)
		}
		joined := formatOrphanMountWarning(got)
		for _, want := range []string{"3 orphaned or stale mounts detected", "duplicate stacked mount", "not responding", nested, busy} {
			if !strings.Contains(joined, want) {
				t.Errorf("warning %q missing %q", joined, want)
			}
		}
	})

	t.Run("stopped daemon plus stale nfsstat does not double count", func(t *testing.T) {
		entries := []mountEntry{
			{MountPoint: mnt, FSType: "nfs", Source: ownSrc},
		}
		reports, err := parseNFSMountReports([]byte(`{
			"` + ownSrc + `": {
				"Mount Point": "` + mnt + `",
				"Status flags": {"Flags": ["not responding"]}
			}
		}`))
		if err != nil {
			t.Fatal(err)
		}
		got := detectOrphanMounts(mnt, state, false, entries, reports)
		if len(got) != 1 {
			t.Fatalf("got %d orphans (%+v), want 1 (must enrich rather than duplicate)", len(got), got)
		}
		if !strings.Contains(got[0].Reason, "not running") || !strings.Contains(got[0].Reason, "not responding") {
			t.Fatalf("reason %q should include both stopped-daemon and stale-NFS details", got[0].Reason)
		}
	})

	t.Run("non-ovnfs mounts are ignored", func(t *testing.T) {
		entries := []mountEntry{
			{MountPoint: mnt, FSType: "nfs", Source: "10.0.0.5:/export/data"},
			{MountPoint: filepath.Join(mnt, "corp"), FSType: "nfs4", Source: "fileserver.corp:/home"},
			{MountPoint: filepath.Join(mnt, "nas"), FSType: "smbfs", Source: "//user@nas.local/backups"},
			{MountPoint: filepath.Join(mnt, "other-smb"), FSType: "cifs", Source: "//127.0.0.1/not-ovnfs"},
			{MountPoint: filepath.Join(mnt, "sshfs"), FSType: "fuse", Source: "sshfs#user@host:/"},
			{MountPoint: filepath.Join(mnt, "local"), FSType: "apfs", Source: "/dev/disk3s5"},
		}
		reports, err := parseNFSMountReports([]byte(`{
			"10.0.0.5:/export/data": {
				"Mount Point": "` + mnt + `",
				"Status flags": {"Flags": ["not responding"]}
			}
		}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := detectOrphanMounts(mnt, state, false, entries, reports); len(got) != 0 {
			t.Fatalf("non-ovnfs mounts were falsely reported: %+v", got)
		}
	})

	t.Run("foreign daemon state skipped when daemon not running", func(t *testing.T) {
		entries := []mountEntry{
			{MountPoint: mnt, FSType: "nfs", Source: otherSrc},
		}
		reports, err := parseNFSMountReports([]byte(`{
			"` + otherSrc + `": {
				"Mount Point": "` + mnt + `",
				"Current mount parameters": {
					"NFS parameters": ["vers=3", "port=` + nfsSocket(otherState) + `"]
				},
				"Status flags": {"Flags": []}
			}
		}`))
		if err != nil {
			t.Fatal(err)
		}
		// Querying an idle --state must not falsely flag a live default daemon's mount.
		if got := detectOrphanMounts(mnt, state, false, entries, reports); len(got) != 0 {
			t.Fatalf("foreign state mount falsely flagged: %+v", got)
		}
		// Querying the owning --state when stopped DOES flag it.
		if got := detectOrphanMounts(mnt, otherState, false, entries, reports); len(got) != 1 {
			t.Fatalf("own stopped state mount = %+v, want 1", got)
		}
	})

	t.Run("relative mount and state paths normalized", func(t *testing.T) {
		t.Chdir(root)
		entries := []mountEntry{
			{MountPoint: mnt, FSType: "nfs", Source: ownSrc},
		}
		got := detectOrphanMounts("./checkouts", "./state", false, entries, nil)
		if len(got) != 1 || got[0].Path != mnt {
			t.Fatalf("relative --mount detection = %+v, want 1 match for %q", got, mnt)
		}
		// Relative foreign state is also normalized before socket comparison.
		if got := detectOrphanMounts("./checkouts", "./other-state", false, entries, nil); len(got) != 0 {
			t.Fatalf("relative foreign state falsely flagged: %+v", got)
		}
	})

	t.Run("empty mount root", func(t *testing.T) {
		if got := detectOrphanMounts("", state, true, []mountEntry{{MountPoint: mnt, FSType: "nfs", Source: ownSrc}}, nil); len(got) != 0 {
			t.Fatalf("empty mountRoot returned %+v", got)
		}
	})
}

func TestMatchMountNfsstatOmitsMountPath(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only nfsstat inspection")
	}
	dir := filepath.Join(t.TempDir(), "mnt")
	canonical := mountPath(dir)
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	addr := &net.UnixAddr{Name: filepath.Join(t.TempDir(), "nfs.sock"), Net: "unix"}
	report := `{
		"<` + addr.Name + `>:/": {
			"Mount Point": "` + canonical + `",
			"Current mount parameters": {
				"General mount flags": {"Flags": ["noatime", "nobrowse"]},
				"NFS parameters": ["vers=3", "port=` + addr.Name + `", "mountport=` + addr.Name + `", "locallocks", "nordirplus", "intr", "rsize=131072", "wsize=131072"]
			}
		}
	}`
	bin := t.TempDir()
	fake := filepath.Join(bin, "nfsstat")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\necho 'nfsstat: warnx: unrelated mount' >&2\ncat <<'EOF'\n" + report + "\nEOF\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := nfsstatBin
	nfsstatBin = fake
	t.Cleanup(func() { nfsstatBin = prev })

	if err := matchMount("nfs", addr, dir, mountSettings{}); err != nil {
		t.Fatalf("matchMount: %v", err)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := strings.Fields(string(raw))
	wantArgs := []string{"-f", "JSON", "-m"}
	if strings.Join(gotArgs, " ") != strings.Join(wantArgs, " ") {
		t.Fatalf("nfsstat args = %v, want %v (must not pass mount path)", gotArgs, wantArgs)
	}
}
