//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// nfsstatBin is the macOS nfsstat binary invoked directly so production calls
// never walk PATH (which may contain a stalled mount). Overridden in tests.
var nfsstatBin = "/usr/bin/nfsstat"

// smbClientPort is 0: mount_smbfs and mount.cifs dial any port.
func smbClientPort() int { return 0 }

// mountRoots is empty: Unix kernels resolve absolute links through the mount.
func mountRoots(string) []string { return nil }

// smbAccount is empty: mount_smbfs and mount.cifs connect as guest.
func smbAccount(string) (user, password string, err error) { return "", "", nil }

// mountServer mounts the localhost NFS or SMB server at addr on mount with the
// system client with the requested settings.
func mountServer(proto string, addr net.Addr, mount, user, password string, settings mountSettings) error {
	if err := settings.validate(); err != nil {
		return err
	}
	cmd := mountCmd(proto, addr, mount, settings, "ovnfs", user, password)
	_, err := mountOutput(context.Background(), cmd)
	return err
}

// matchMount preserves compatible mounts. macOS cannot update NFS buffer
// sizes in place, so mismatched parameters require a bounded forced unmount.
func matchMount(proto string, addr net.Addr, dir string, settings mountSettings) error {
	if err := settings.validate(); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" && proto == "nfs" {
		// Without a path nfsstat reads every NFS mount from the kernel's
		// records; passing dir touches the mount and can block on a stale
		// or restarting server.
		out, err := mountOutput(context.Background(), []string{nfsstatBin, "-f", "JSON", "-m"})
		if err != nil {
			return err
		}
		cmd := mountCmd(proto, addr, dir, settings, "ovnfs", "", "")
		reason, err := nfsMountMismatch(out, mountPath(dir), cmd)
		if err != nil {
			return err
		}
		if reason == "" {
			return nil
		}
		log.Printf("replacing NFS mount at %s: %s; forcing unmount (open handles and unflushed writes may be lost)", dir, reason)
		if err := unmount(dir, true); err != nil {
			return fmt.Errorf("replacing NFS mount: %w", err)
		}
		return mountServer(proto, addr, dir, "", "", settings)
	}
	if current, ok := mountAtime(dir); !ok || current == settings.Atime {
		return nil
	}
	cmd := remountCmd(dir, atimeOption(settings.Atime))
	_, err := mountOutput(context.Background(), cmd)
	return err
}

// claimMount lets a starting daemon on state reconcile the mount already at
// dir only when the mount is its own: one dialing state's NFS socket or
// savedPort, the TCP port it last served. A mount whose server cannot be read
// counts as its own. The mount default does not depend on the state, so a
// daemon on another state would otherwise replace a live daemon's mount, and
// with it every checkout that daemon serves.
func claimMount(dir, state string, savedPort int) error {
	server, err := mountedServer(dir)
	if err != nil {
		return fmt.Errorf("reading the server of the mount at %s: %w", dir, err)
	}
	if foreignServer(server, state, savedPort) {
		return fmt.Errorf("%s is mounted from %s, not by this daemon (state %s): stop the daemon serving it (unmount it if none does) or pass this daemon its own --mount", dir, server, state)
	}
	return nil
}

// foreignServer reports whether a mount dialing server belongs to another
// server than the daemon on state, which last served TCP on savedPort (0 when
// it served none or the NFS socket). server is an NFS socket path or a TCP
// host:port; "", unreadable, counts as the daemon's own.
func foreignServer(server, state string, savedPort int) bool {
	if server == "" {
		return false
	}
	if filepath.IsAbs(server) {
		return mountPath(server) != mountPath(nfsSocket(state))
	}
	host, port, err := net.SplitHostPort(server)
	return err != nil || host != "127.0.0.1" || savedPort == 0 || port != strconv.Itoa(savedPort)
}

// makeMountPoint creates the directory the mount covers.
func makeMountPoint(dir string) error { return os.MkdirAll(dir, 0o755) }

// unmount detaches either protocol; an already removed mount counts as success.
func unmount(dir string, force bool) error {
	if !mounted(dir) {
		return nil
	}
	args := []string{"umount", dir}
	if force {
		args = []string{"umount", "-f", dir}
	}
	if _, err := mountOutput(context.Background(), args); err != nil {
		var hung *hungCommand
		if errors.As(err, &hung) && hung.pid > 0 {
			log.Printf("%s of %s passed its deadline; pid %d can still hold the mount point", hung.name, dir, hung.pid)
		}
		return err
	}
	if mounted(dir) {
		return fmt.Errorf("%s is still mounted after umount", dir)
	}
	return nil
}

// mountSpellings are the names a working directory inside the mount can give
// it: as reported and with its parent's symlinks resolved.
func mountSpellings(mount string) []string {
	return []string{mount, mountPath(mount)}
}

// mountPath resolves aliases in the parent without entering a possibly hung mount.
func mountPath(dir string) string {
	dir = filepath.Clean(dir)
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return dir
	}
	return filepath.Join(parent, filepath.Base(dir))
}

// mountEntry describes an OS mount table record read without touching the mount.
type mountEntry struct {
	MountPoint string
	FSType     string
	Source     string
}

// nfsSocketFromSource extracts the Unix socket path from a macOS mount_nfs
// source of the form "</path/to/nfs.sock>:/". It returns "" otherwise.
func nfsSocketFromSource(source string) string {
	host, _, ok := strings.Cut(source, ":/")
	if !ok {
		return ""
	}
	if strings.HasPrefix(host, "<") && strings.HasSuffix(host, ">") {
		sock := host[1 : len(host)-1]
		if filepath.IsAbs(sock) {
			return sock
		}
	}
	return ""
}

// isOvnfsNFSSource reports whether an NFS mount source belongs to ovnfs:
// either a loopback TCP mount ("127.0.0.1:/") or a macOS Unix-socket mount
// ("</path/to/nfs.sock>:/").
func isOvnfsNFSSource(source string) bool {
	if source == "127.0.0.1:/" {
		return true
	}
	if sock := nfsSocketFromSource(source); sock != "" && filepath.Base(sock) == "nfs.sock" {
		return true
	}
	return false
}

// isOvnfsMount reports whether a mount table entry belongs to ovnfs rather
// than an unrelated local, generic FUSE, remote NFS, or foreign SMB mount.
func isOvnfsMount(fstype, source string) bool {
	switch strings.ToLower(fstype) {
	case "fuse.ovnfs", "ovnfs":
		return true
	case "nfs", "nfs4":
		return isOvnfsNFSSource(source)
	case "smbfs", "cifs", "smb3":
		u, err := url.Parse("smb:" + source)
		return err == nil && u.Hostname() == "127.0.0.1" && strings.Trim(u.Path, "/") == "ovnfs"
	default:
		return false
	}
}

// nfsReportSocket extracts the Unix socket path from an nfsstat entry's source
// or current port parameter, returning "" for non-socket mounts.
func nfsReportSocket(rep nfsMountEntry) string {
	if sock := nfsSocketFromSource(rep.Source); sock != "" {
		return sock
	}
	for _, p := range rep.Report.Current.Parameters {
		if port, ok := strings.CutPrefix(p, "port="); ok && filepath.IsAbs(port) {
			return port
		}
	}
	return ""
}

// isForeignStateSocket reports whether sock is an NFS Unix socket belonging to
// a daemon on a different state directory than state.
func isForeignStateSocket(sock, state string) bool {
	if sock == "" || state == "" {
		return false
	}
	if !filepath.IsAbs(state) {
		if abs, err := filepath.Abs(state); err == nil {
			state = abs
		}
	}
	return mountPath(sock) != mountPath(nfsSocket(state))
}

// staleNFSStatusFlag returns the first macOS nfsstat status flag indicating a
// stale, unresponsive, or stuck-unmounting NFS mount.
func staleNFSStatusFlag(flags []string) string {
	for _, f := range flags {
		flag := strings.TrimSpace(f)
		switch strings.ToLower(flag) {
		case "not responding", "dead", "unmounting", "stale":
			return flag
		}
	}
	return ""
}

// mountRelated classifies mp relative to the canonical mount root: "root" when
// equal, "nested" when strictly beneath it, "busy" when it is a moved-aside
// <root>.busy-* sibling, and "" otherwise.
func mountRelated(mp, root string) string {
	mp = filepath.Clean(mp)
	if mp == root {
		return "root"
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	if strings.HasPrefix(mp, prefix) {
		return "nested"
	}
	if filepath.Dir(mp) == filepath.Dir(root) && strings.HasPrefix(filepath.Base(mp), filepath.Base(root)+busySuffix) {
		return "busy"
	}
	return ""
}

// detectOrphanMounts identifies orphaned, stacked, or stale ovnfs mounts
// associated with mountRoot using only non-blocking mount-table entries and
// optional nfsstat JSON reports. When daemonRunning is false, mounts backed by
// another daemon state's NFS socket are skipped so querying an idle --state
// does not flag another live daemon's mount.
func detectOrphanMounts(mountRoot, state string, daemonRunning bool, entries []mountEntry, nfsReports []nfsMountEntry) []orphanMount {
	if mountRoot == "" {
		return nil
	}
	if !filepath.IsAbs(mountRoot) {
		if abs, err := filepath.Abs(mountRoot); err == nil {
			mountRoot = abs
		}
	}
	if state != "" && !filepath.IsAbs(state) {
		if abs, err := filepath.Abs(state); err == nil {
			state = abs
		}
	}
	root := mountPath(mountRoot)
	var orphans []orphanMount
	reportedIdx := make(map[string]int)
	record := func(mp, reason string) {
		reportedIdx[mp] = len(orphans)
		orphans = append(orphans, orphanMount{Path: mp, Reason: reason})
	}

	atRoot := 0
	for _, e := range entries {
		if e.MountPoint == "" || !isOvnfsMount(e.FSType, e.Source) {
			continue
		}
		if !daemonRunning && isForeignStateSocket(nfsSocketFromSource(e.Source), state) {
			continue
		}
		mp := filepath.Clean(e.MountPoint)
		switch mountRelated(mp, root) {
		case "root":
			atRoot++
			if !daemonRunning {
				record(mp, "stale mount left mounted while daemon is not running")
			} else if atRoot > 1 {
				record(mp, "duplicate stacked mount")
			}
		case "nested":
			record(mp, "orphaned mount under mount root")
		case "busy":
			record(mp, "orphaned busy mount point")
		}
	}

	for _, rep := range nfsReports {
		if rep.Report.Mount == "" || !isOvnfsNFSSource(rep.Source) {
			continue
		}
		if !daemonRunning && isForeignStateSocket(nfsReportSocket(rep), state) {
			continue
		}
		mp := filepath.Clean(rep.Report.Mount)
		rel := mountRelated(mp, root)
		if rel == "" {
			continue
		}
		if flag := staleNFSStatusFlag(rep.Report.Status.Flags); flag != "" {
			staleNote := "stale NFS mount: " + flag
			if idx, exists := reportedIdx[mp]; exists {
				if !strings.Contains(orphans[idx].Reason, staleNote) {
					orphans[idx].Reason += "; " + staleNote
				}
			} else {
				record(mp, staleNote)
			}
			continue
		}
		if _, exists := reportedIdx[mp]; exists {
			continue
		}
		switch rel {
		case "root":
			if !daemonRunning {
				record(mp, "stale mount left mounted while daemon is not running")
			}
		case "nested":
			record(mp, "orphaned mount under mount root")
		case "busy":
			record(mp, "orphaned busy mount point")
		}
	}
	return orphans
}

// findOrphanMounts inspects the OS mount table (and on macOS, `nfsstat -f JSON -m`
// when any ovnfs NFS mount is present at or under mountRoot) for orphaned or
// stale mounts. It is strictly read-only and never touches the mounted filesystem.
func findOrphanMounts(mountRoot, state string, daemonRunning bool) []orphanMount {
	if mountRoot == "" {
		return nil
	}
	if !filepath.IsAbs(mountRoot) {
		if abs, err := filepath.Abs(mountRoot); err == nil {
			mountRoot = abs
		}
	}
	if state != "" && !filepath.IsAbs(state) {
		if abs, err := filepath.Abs(state); err == nil {
			state = abs
		}
	}
	entries, err := mountEntries()
	if err != nil {
		return nil
	}
	var nfsReports []nfsMountEntry
	if runtime.GOOS == "darwin" {
		root := mountPath(mountRoot)
		hasRelatedNFS := false
		for _, e := range entries {
			if strings.EqualFold(e.FSType, "nfs") && isOvnfsMount(e.FSType, e.Source) &&
				mountRelated(e.MountPoint, root) != "" &&
				!(!daemonRunning && isForeignStateSocket(nfsSocketFromSource(e.Source), state)) {
				hasRelatedNFS = true
				break
			}
		}
		if hasRelatedNFS {
			if out, err := mountOutput(context.Background(), []string{nfsstatBin, "-f", "JSON", "-m"}); err == nil {
				if parsed, err := parseNFSMountReports(out); err == nil {
					nfsReports = parsed
				}
			}
		}
	}
	return detectOrphanMounts(mountRoot, state, daemonRunning, entries, nfsReports)
}
