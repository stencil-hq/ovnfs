//go:build darwin

package main

import (
	"context"
	"net"
	"net/url"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// mounted reads cached mount records without issuing I/O to a mounted
// filesystem; it errs toward true when they cannot be read.
func mounted(dir string) bool {
	_, found, err := mountRecord(dir)
	return found || err != nil
}

// mountAtime reports whether the mount at dir updates access times; ok is
// false when dir is not a mount point or the records cannot be read.
func mountAtime(dir string) (atime, ok bool) {
	entry, found, err := mountRecord(dir)
	if err != nil || !found {
		return false, false
	}
	return entry.Flags&unix.MNT_NOATIME == 0, true
}

// remountCmd updates the mount at dir with generic option opt. An update
// replaces every generic flag, so it restates mountCmd's nobrowse.
func remountCmd(dir, opt string) []string {
	return []string{"mount", "-u", "-o", "nobrowse," + opt, dir}
}

// mountedServer returns the server the NFS or SMB mount at dir dials: an NFS
// socket path or a host:port. It is "" when dir holds neither or the mount
// names no port.
func mountedServer(dir string) (string, error) {
	entry, found, err := mountRecord(dir)
	if err != nil || !found {
		return "", err
	}
	from := unix.ByteSliceToString(entry.Mntfromname[:])
	switch unix.ByteSliceToString(entry.Fstypename[:]) {
	case "nfs":
		// Without a path nfsstat reads every NFS mount from the kernel's
		// records; with one it waits for the mount's server, which may be
		// gone or, on a restart, not serve yet.
		out, err := mountOutput(context.Background(), []string{nfsstatBin, "-f", "JSON", "-m"})
		if err != nil {
			return "", err
		}
		params, err := nfsMountParameters(out, mountPath(dir))
		if err != nil {
			return "", err
		}
		port := params["port"]
		if port == "" || filepath.IsAbs(port) {
			return port, nil
		}
		host, _, _ := strings.Cut(from, ":/")
		return net.JoinHostPort(host, port), nil
	case "smbfs":
		if u, err := url.Parse("smb:" + from); err == nil && u.Port() != "" {
			return net.JoinHostPort(u.Hostname(), u.Port()), nil
		}
	}
	return "", nil
}

// mountRecord finds dir's cached mount record.
func mountRecord(dir string) (unix.Statfs_t, bool, error) {
	target := mountPath(dir)
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return unix.Statfs_t{}, false, err
	}
	entries := make([]unix.Statfs_t, count+16)
	count, err = unix.Getfsstat(entries, unix.MNT_NOWAIT)
	if err != nil {
		return unix.Statfs_t{}, false, err
	}
	for _, entry := range entries[:count] {
		if unix.ByteSliceToString(entry.Mntonname[:]) == target {
			return entry, true, nil
		}
	}
	return unix.Statfs_t{}, false, nil
}

// mountEntries returns every cached mount record without issuing I/O to any
// mounted filesystem.
func mountEntries() ([]mountEntry, error) {
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	entries := make([]unix.Statfs_t, count+16)
	count, err = unix.Getfsstat(entries, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	out := make([]mountEntry, 0, count)
	for _, entry := range entries[:count] {
		out = append(out, mountEntry{
			MountPoint: unix.ByteSliceToString(entry.Mntonname[:]),
			FSType:     unix.ByteSliceToString(entry.Fstypename[:]),
			Source:     unix.ByteSliceToString(entry.Mntfromname[:]),
		})
	}
	return out, nil
}
