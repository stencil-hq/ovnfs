package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/release"
	"github.com/stencil-hq/ovnfs/internal/release/releasetest"
)

func TestBelow(t *testing.T) {
	for _, c := range []struct {
		floor, want string
		below       bool
	}{
		{"0.12.0", "0.12.4", true},  // raised to the rule's floor
		{"0.12.0", "0.13.1", true},  // across a minor
		{"0.13.1", "0.13.1", false}, // already there
		{"0.14.0", "0.13.1", false}, // set higher by hand: stays, and passes the check
		{"1.0.0", "0.13.1", false},
		{"0.9.10", "0.10.0", true}, // numeric, not lexical
	} {
		if got := below(c.floor, c.want); got != c.below {
			t.Errorf("below(%s, %s) = %v, want %v", c.floor, c.want, got, c.below)
		}
	}
}

var tags = []string{"v0.9.0", "v0.12.0", "v0.12.3", "v0.12.10", "v0.13.0", "v0.13.1", "v1.0.0", "v1.0.1", "v0.14.0-rc.1", "nightly"}

// service serves signed manifests for the releases of published only, as
// build.stencil.so serves those CI signed.
func service(t *testing.T, published ...string) release.Service {
	key := releasetest.Key(t)
	s := releasetest.NewServer(t, "0.0.0")
	for _, v := range published {
		manifest, signature := releasetest.Sign(t, key, releasetest.Manifest(v, releasetest.Entry("linux", "amd64", []byte(v))))
		s.PublishManifest(v, manifest, signature)
	}
	return s.Service(&key.PublicKey)
}

func TestFloorForSkipsUnpublishedReleases(t *testing.T) {
	s := service(t, "0.9.0", "0.12.0", "0.12.3", "0.13.0", "1.0.0")
	ctx := context.Background()
	for _, c := range []struct {
		cut, want string
		ok        bool
	}{
		{"v0.13.2", "0.12.3", true}, // same-minor releases and the unpublished v0.12.10 are skipped
		{"v0.13.0", "0.12.3", true},
		{"v0.14.0", "0.13.0", true}, // v0.13.1 never published
		{"v1.0.2", "0.13.0", true},  // across the major boundary
		{"v1.1.0", "1.0.0", true},
		{"v0.9.5", "", false}, // nothing of an earlier minor
	} {
		got, ok, err := floorFor(ctx, s, tags, c.cut)
		if err != nil || got != c.want || ok != c.ok {
			t.Errorf("floorFor(%s) = %q, %v, %v; want %q, %v", c.cut, got, ok, err, c.want, c.ok)
		}
	}
	// A manifest the pinned keys do not verify is no evidence of anything.
	forged := service(t, "0.12.3")
	forged.Keys = s.Keys
	if _, _, err := floorFor(ctx, forged, tags, "v0.13.2"); err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Errorf("floorFor with a forged manifest err = %v", err)
	}
}

// installers writes install.sh and install.ps1 with floor into a fresh
// directory and returns it.
func installers(t *testing.T, floor string) string {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "install.sh"), []byte("#!/bin/sh\nMIN_VERSION=\""+floor+"\"\r\necho\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "install.ps1"), []byte("$MinVersion = \""+floor+"\"\n"), 0o644)
	return dir
}

func floorsIn(t *testing.T, dir string) (sh, ps string) {
	for file, pattern := range floors {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		m := pattern.FindSubmatch(data)
		if file == "install.sh" {
			sh = string(m[1])
		} else {
			ps = string(m[1])
		}
	}
	return sh, ps
}

func TestRun(t *testing.T) {
	s := service(t, "0.12.0", "0.12.3", "0.13.0")
	ctx := context.Background()
	for _, c := range []struct {
		name, floor, cut string
		check            bool
		want             string // floor afterwards
		err              string
	}{
		{name: "raise", floor: "0.12.0", cut: "v0.13.2", want: "0.12.3"},
		{name: "check below", floor: "0.12.0", cut: "v0.13.2", check: true, want: "0.12.0", err: "needs at least 0.12.3"},
		{name: "check at", floor: "0.12.3", cut: "v0.13.2", check: true, want: "0.12.3"},
		{name: "hand-set higher stays", floor: "0.13.0", cut: "v0.13.2", want: "0.13.0"},
		{name: "check hand-set higher", floor: "0.13.0", cut: "v0.13.2", check: true, want: "0.13.0"},
		{name: "check typo above every tag", floor: "1.3.0", cut: "v0.13.2", check: true, want: "1.3.0", err: "above every release tag"},
		{name: "raise refuses a typo", floor: "10.0.0", cut: "v0.13.2", want: "10.0.0", err: "above every release tag"},
		{name: "nothing published earlier stays", floor: "0.9.0", cut: "v0.12.5", want: "0.9.0"},
		{name: "check nothing published earlier", floor: "0.9.0", cut: "v0.12.5", check: true, want: "0.9.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := installers(t, c.floor)
			err := run(ctx, s, dir, tags, c.cut, c.check)
			if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Fatalf("run err = %v, want %q", err, c.err)
			}
			if sh, ps := floorsIn(t, dir); sh != c.want || ps != c.want {
				t.Fatalf("floors = %s, %s; want %s", sh, ps, c.want)
			}
		})
	}
}
