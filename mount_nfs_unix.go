//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// nfsMountReport is the current, not original, configuration from nfsstat -f JSON -m.
type nfsMountReport struct {
	Mount   string `json:"Mount Point"`
	Current struct {
		General struct {
			Flags []string `json:"Flags"`
		} `json:"General mount flags"`
		Parameters []string `json:"NFS parameters"`
	} `json:"Current mount parameters"`
	Status struct {
		Flags []string `json:"Flags"`
	} `json:"Status flags"`
}

// nfsMountEntry pairs the source key and mount report from `nfsstat -f JSON -m`.
type nfsMountEntry struct {
	Source string
	Report nfsMountReport
}

// parseNFSMountReports decodes the top-level JSON object from
// `nfsstat -f JSON -m`, preserving all entries even when two mounts share the
// same source key.
func parseNFSMountReports(data []byte) ([]nfsMountEntry, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decoding NFS mount parameters: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("decoding NFS mount parameters: expected JSON object, got %v", tok)
	}
	var entries []nfsMountEntry
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("decoding NFS mount parameters: %w", err)
		}
		source, ok := k.(string)
		if !ok {
			return nil, fmt.Errorf("decoding NFS mount parameters: expected string key, got %T", k)
		}
		var report nfsMountReport
		if err := dec.Decode(&report); err != nil {
			return nil, fmt.Errorf("decoding NFS mount parameters: %w", err)
		}
		entries = append(entries, nfsMountEntry{Source: source, Report: report})
	}
	tok, err = dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decoding NFS mount parameters: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '}' {
		return nil, fmt.Errorf("decoding NFS mount parameters: expected end of JSON object, got %v", tok)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("decoding NFS mount parameters: unexpected trailing data")
	}
	return entries, nil
}

// nfsMountMismatch identifies the first expected option absent from the live
// mount. Unreadable or missing reports fail closed, without unmounting anything.
func nfsMountMismatch(data []byte, mount string, command []string) (string, error) {
	actual, err := nfsMountParameters(data, mount)
	if err != nil {
		return "", err
	}
	var expected string
	for i, arg := range command {
		if arg == "-o" && i+1 < len(command) {
			expected = command[i+1]
			break
		}
	}
	if expected == "" {
		return "", fmt.Errorf("NFS mount command has no options")
	}
	for option := range strings.SplitSeq(expected, ",") {
		key, want, _ := strings.Cut(option, "=")
		if key == "atime" {
			if _, disabled := actual["noatime"]; disabled {
				return "access times are disabled", nil
			}
			continue
		}
		keys := []string{key}
		if key == "rwsize" {
			keys = []string{"rsize", "wsize"}
		}
		for _, key := range keys {
			got, present := actual[key]
			if !present {
				return fmt.Sprintf("missing %s", key), nil
			}
			if got != want {
				return fmt.Sprintf("%s=%s, expected %s", key, got, want), nil
			}
		}
	}
	return "", nil
}

// nfsMountParameters reads the current flags and NFS parameters of the mount
// at mount from an nfsstat -f JSON -m report, keyed by option name.
func nfsMountParameters(data []byte, mount string) (map[string]string, error) {
	entries, err := parseNFSMountReports(data)
	if err != nil {
		return nil, err
	}
	target := filepath.Clean(mount)
	for _, entry := range entries {
		if entry.Report.Mount == "" || filepath.Clean(entry.Report.Mount) != target {
			continue
		}
		if len(entry.Report.Current.Parameters) == 0 {
			return nil, fmt.Errorf("NFS mount %s has no current parameters", mount)
		}
		actual := make(map[string]string)
		for _, options := range [][]string{entry.Report.Current.General.Flags, entry.Report.Current.Parameters} {
			for _, option := range options {
				key, value, _ := strings.Cut(option, "=")
				actual[key] = value
			}
		}
		return actual, nil
	}
	return nil, fmt.Errorf("NFS mount %s missing from nfsstat", mount)
}
