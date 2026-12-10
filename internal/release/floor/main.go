// Command floor keeps the version floor of install.sh and install.ps1: the
// oldest release a latest install accepts, so a build service replaying an
// older signed release cannot hand it to new installs. The floor is the
// release before the newest one, lagging a release so installs keep working
// while a new release is still publishing.
//
//	go run ./internal/release/floor              # floor := the newest release tag; commit, then tag the next release
//	go run ./internal/release/floor -check v1.2.3 # fails unless the floor is the release before v1.2.3
//
// release.yml runs the check before publishing anything.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/stencil-hq/ovnfs/internal/release"
)

// floors locate the floor in each installer; the first group is the version.
var floors = map[string]*regexp.Regexp{
	"install.sh":  regexp.MustCompile(`(?m)^MIN_VERSION="(\d+\.\d+\.\d+)"\r?$`),
	"install.ps1": regexp.MustCompile(`(?m)^\$MinVersion = "(\d+\.\d+\.\d+)"\r?$`),
}

func main() {
	check := flag.String("check", "", "fail unless the floor is the release before this tag")
	flag.Parse()
	if err := run(*check); err != nil {
		fmt.Fprintln(os.Stderr, "floor:", err)
		os.Exit(1)
	}
}

func run(check string) error {
	if check != "" && !release.IsTag(check) {
		return fmt.Errorf("%s is not a release tag", check)
	}
	out, err := exec.Command("git", "tag", "--list", "v*").Output()
	if err != nil {
		return fmt.Errorf("git tag: %w", err)
	}
	// The newest release, before check when given.
	var prev string
	for tag := range strings.FieldsSeq(string(out)) {
		if release.IsTag(tag) && (check == "" || release.Compare(tag, check) < 0) && (prev == "" || release.Compare(tag, prev) > 0) {
			prev = tag
		}
	}
	if prev == "" {
		return errors.New("no earlier release tag")
	}
	want := strings.TrimPrefix(prev, "v")
	for file, pattern := range floors {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		m := pattern.FindSubmatchIndex(data)
		if m == nil {
			return fmt.Errorf("%s has no version floor matching %s", file, pattern)
		}
		got := string(data[m[2]:m[3]])
		if check != "" {
			if got != want {
				return fmt.Errorf("%s accepts latest installs from %s, but the release before %s is %s: run go run ./internal/release/floor and commit before tagging", file, got, check, prev)
			}
			continue
		}
		if got == want {
			continue
		}
		updated := append(append(append([]byte{}, data[:m[2]]...), want...), data[m[3]:]...)
		if err := os.WriteFile(file, updated, 0o644); err != nil {
			return err
		}
		fmt.Printf("%s: floor %s -> %s\n", file, got, want)
	}
	return nil
}
