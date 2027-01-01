//go:build linux

package main

import (
	"net"
	"os"
	"slices"
	"strings"
)

// mounted matches procfs mount records without querying the mounted
// filesystem; it errs toward true when they cannot be read.
func mounted(dir string) bool {
	_, found, err := mountOptions(dir)
	return found || err != nil
}

// mountAtime reports whether the mount at dir updates access times; ok is
// false when dir is not a mount point or the records cannot be read.
func mountAtime(dir string) (atime, ok bool) {
	opts, found, err := mountOptions(dir)
	if err != nil || !found {
		return false, false
	}
	return !slices.Contains(strings.Split(opts, ","), "noatime"), true
}

// remountCmd updates the mount at dir with generic option opt.
func remountCmd(dir, opt string) []string {
	return []string{"mount", "-o", "remount," + opt, dir}
}

// mountOptions returns the per-mount options of dir's procfs mount record.
func mountOptions(dir string) (string, bool, error) {
	fields, found, err := mountInfo(dir)
	if err != nil || !found {
		return "", found, err
	}
	return fields[5], true, nil
}

// mountedServer returns the host:port the NFS or CIFS mount at dir dials, from
// its port option; it is "" when dir holds neither or the mount names no port.
func mountedServer(dir string) (string, error) {
	fields, found, err := mountInfo(dir)
	if err != nil || !found {
		return "", err
	}
	// Optional fields end at "-", which the type, source and superblock
	// options follow.
	sep := slices.Index(fields[6:], "-") + 6
	if sep < 6 || len(fields) < sep+4 {
		return "", nil
	}
	fstype, source, super := fields[sep+1], fields[sep+2], fields[sep+3]
	var host string
	switch fstype {
	case "nfs", "nfs4":
		host, _, _ = strings.Cut(source, ":")
	case "cifs", "smb3":
		host, _, _ = strings.Cut(strings.TrimPrefix(source, "//"), "/")
	default:
		return "", nil
	}
	for opt := range strings.SplitSeq(super, ",") {
		if port, ok := strings.CutPrefix(opt, "port="); ok {
			return net.JoinHostPort(host, port), nil
		}
	}
	return "", nil
}

// mountInfo returns the fields of dir's procfs mount record, its mount point
// unescaped.
func mountInfo(dir string) ([]string, bool, error) {
	target := mountPath(dir)
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, false, err
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 6 && unescape.Replace(fields[4]) == target {
			fields[4] = target
			return fields, true, nil
		}
	}
	return nil, false, nil
}

// mountEntries returns all procfs mount records without querying any mounted
// filesystem.
func mountEntries() ([]mountEntry, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var out []mountEntry
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 7 {
			continue
		}
		sep := slices.Index(fields[6:], "-")
		if sep < 0 {
			continue
		}
		sep += 6
		if len(fields) < sep+3 {
			continue
		}
		out = append(out, mountEntry{
			MountPoint: unescape.Replace(fields[4]),
			FSType:     fields[sep+1],
			Source:     unescape.Replace(fields[sep+2]),
		})
	}
	return out, nil
}
