// Command floor keeps the version floor of install.sh and install.ps1: the
// oldest release a latest install accepts, so a build service replaying an
// older signed release cannot hand it to new installs. The floor trails the
// release being cut by at least a minor version: it is the newest published
// release whose major.minor is below that release's (cutting v0.13.2 → the
// newest v0.12.x; cutting v1.0.0 → the newest v0.x.y), so installs keep working
// while a release, and any patch releases of its minor, are still publishing.
// A release counts as published once the build service ([release.URL]) serves
// its manifest signed with the pinned release key; tags without one are
// skipped. The rule only ever raises the floor: one set higher by hand (the
// first release with a signed manifest) stays, as does any floor when no
// release qualifies. A floor above the newest release tag is refused as a typo.
//
//	go run ./internal/release/floor v1.2.3        # raise the floor for cutting v1.2.3; commit, then tag v1.2.3
//	go run ./internal/release/floor -check v1.2.3 # fails while the floor is below that, or above every release
//
// release.yml runs the check before publishing anything.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	out, err := exec.Command("git", "tag", "--list", "v*").Output()
	if err == nil {
		err = run(context.Background(), release.Stencil(), ".", strings.Fields(string(out)), flag.Arg(0), *check)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "floor:", err)
		os.Exit(1)
	}
}

// floorFor is the floor for cutting release tag cut: the newest of tags (release
// tags and anything else) whose major.minor is below cut's and whose signed
// manifest s serves, as X.Y.Z, and false when there is none.
func floorFor(ctx context.Context, s release.Service, tags []string, cut string) (string, bool, error) {
	var candidates []string
	for _, tag := range tags {
		if release.IsTag(tag) && release.Compare(minor(tag), minor(cut)) < 0 {
			candidates = append(candidates, tag)
		}
	}
	slices.SortFunc(candidates, func(a, b string) int { return release.Compare(b, a) })
	for _, tag := range candidates {
		version := strings.TrimPrefix(tag, "v")
		_, err := s.Manifest(ctx, version)
		if errors.Is(err, release.ErrNoManifest) {
			continue // never published with a signed manifest
		}
		if err != nil {
			return "", false, fmt.Errorf("release %s: %w", tag, err)
		}
		return version, true, nil
	}
	return "", false, nil
}

// minor is the first release of tag's major.minor: v1.2.3 → v1.2.0.
func minor(tag string) string {
	return tag[:strings.LastIndexByte(tag, '.')] + ".0"
}

// below reports whether floor (X.Y.Z) is lower than want (X.Y.Z), which the
// floor is then raised to; a floor at or above want stays.
func below(floor, want string) bool {
	return release.Compare("v"+floor, "v"+want) < 0
}

// run raises, or with check checks, the floors of the installers in dir for
// cutting cut, given the repository's tags.
func run(ctx context.Context, s release.Service, dir string, tags []string, cut string, check bool) error {
	var newest string
	for _, tag := range tags {
		if release.IsTag(tag) && (newest == "" || release.Compare(tag, newest) > 0) {
			newest = tag
		}
	}
	want, ok, err := floorFor(ctx, s, tags, cut)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Printf("no published release before %s's minor version; the floor stays\n", cut)
	}
	for file, pattern := range floors {
		path := filepath.Join(dir, file)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		m := pattern.FindSubmatchIndex(data)
		if m == nil {
			return fmt.Errorf("%s has no version floor matching %s", file, pattern)
		}
		got := string(data[m[2]:m[3]])
		if newest == "" || below(strings.TrimPrefix(newest, "v"), got) {
			return fmt.Errorf("%s accepts latest installs from %s, above every release tag (the newest is %q): a typo?", file, got, newest)
		}
		if !ok || !below(got, want) {
			continue
		}
		if check {
			return fmt.Errorf("%s accepts latest installs from %s, but cutting %s needs at least %s, the newest published release of an earlier minor version: run go run ./internal/release/floor %s and commit before tagging", file, got, cut, want, cut)
		}
		updated := append(append(append([]byte{}, data[:m[2]]...), want...), data[m[3]:]...)
		if err := os.WriteFile(path, updated, 0o644); err != nil {
			return err
		}
		fmt.Printf("%s: floor %s -> %s\n", file, got, want)
	}
	return nil
}
