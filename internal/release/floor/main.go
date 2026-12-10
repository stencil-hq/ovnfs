// Command floor keeps the version floor of install.sh and install.ps1: the
// oldest release a latest install accepts, so a build service replaying an
// older signed release cannot hand it to new installs. The floor trails the
// release being cut by at least a minor version: it is the newest release
// whose major.minor is below that release's (cutting v0.13.2 → the newest
// v0.12.x; cutting v1.0.0 → the newest v0.x.y), so installs keep working while
// a release, and any patch releases of its minor, are still publishing. The
// rule only ever raises the floor: one set higher by hand (the first release
// with a signed manifest) stays, as does any floor when no release qualifies.
//
//	go run ./internal/release/floor v1.2.3        # raise the floor for cutting v1.2.3; commit, then tag v1.2.3
//	go run ./internal/release/floor -check v1.2.3 # fails while the floor is below that
//
// release.yml runs the check before publishing anything.
package main

import (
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
	check := flag.Bool("check", false, "fail unless the floor is the one for cutting the tag")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: floor [-check] vX.Y.Z")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 || !release.IsTag(flag.Arg(0)) {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *check); err != nil {
		fmt.Fprintln(os.Stderr, "floor:", err)
		os.Exit(1)
	}
}

// floorFor is the floor for cutting release tag cut: the newest of tags (release
// tags and anything else) whose major.minor is below cut's, as X.Y.Z, and
// false when there is none.
func floorFor(tags []string, cut string) (string, bool) {
	var floor string
	for _, tag := range tags {
		if release.IsTag(tag) && release.Compare(minor(tag), minor(cut)) < 0 && (floor == "" || release.Compare(tag, floor) > 0) {
			floor = tag
		}
	}
	return strings.TrimPrefix(floor, "v"), floor != ""
}

// below reports whether floor (X.Y.Z) is lower than want (X.Y.Z), which the
// floor is then raised to; a floor at or above want stays.
func below(floor, want string) bool {
	return release.Compare("v"+floor, "v"+want) < 0
}

// minor is the first release of tag's major.minor: v1.2.3 → v1.2.0.
func minor(tag string) string {
	return tag[:strings.LastIndexByte(tag, '.')] + ".0"
}

func run(cut string, check bool) error {
	out, err := exec.Command("git", "tag", "--list", "v*").Output()
	if err != nil {
		return fmt.Errorf("git tag: %w", err)
	}
	want, ok := floorFor(strings.Fields(string(out)), cut)
	if !ok {
		fmt.Printf("no release before %s's minor version; the floor stays\n", cut)
		return nil
	}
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
		if !below(got, want) {
			continue
		}
		if check {
			return fmt.Errorf("%s accepts latest installs from %s, but cutting %s needs at least %s, the newest release of an earlier minor version: run go run ./internal/release/floor %s and commit before tagging", file, got, cut, want, cut)
		}
		updated := append(append(append([]byte{}, data[:m[2]]...), want...), data[m[3]:]...)
		if err := os.WriteFile(file, updated, 0o644); err != nil {
			return err
		}
		fmt.Printf("%s: floor %s -> %s\n", file, got, want)
	}
	return nil
}
