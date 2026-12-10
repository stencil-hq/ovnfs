package main

import (
	"bytes"
	"context"
	"crypto/rsa"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/release"
	"github.com/stencil-hq/ovnfs/internal/release/releasetest"
	"github.com/stencil-hq/ovnfs/internal/release/signed"
)

// TestUpdateVerifiesTheSignedManifest updates a release binary v1.2.0 to the
// served v1.3.0, a copy of this test binary (which TestMain lets pass for
// `ovnfs version`), and checks that update swaps it in only when the release's
// signed manifest vouches for exactly those bytes, leaving the old binary and
// no staged copy behind otherwise.
func TestUpdateVerifiesTheSignedManifest(t *testing.T) {
	if _, ok := release.Targets[release.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH}]; !ok {
		t.Skipf("no release for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OVNFS_TEST_RELEASE", "1")
	key, other := releasetest.Key(t), releasetest.Key(t)
	entry := releasetest.Entry(runtime.GOOS, runtime.GOARCH, binary)
	tampered := append(bytes.Clone(binary[:len(binary)-1]), binary[len(binary)-1]^1)
	bi := &debug.BuildInfo{Main: debug.Module{Path: "github.com/stencil-hq/ovnfs", Version: "v1.2.0"}}

	t.Run("never down", func(t *testing.T) {
		s := releasetest.NewServer(t, "1.1.0")
		s.Publish(runtime.GOOS, runtime.GOARCH, binary)
		manifest, signature := releasetest.Sign(t, key, releasetest.Manifest("1.1.0", entry))
		s.PublishManifest("1.1.0", manifest, signature)
		exe := filepath.Join(t.TempDir(), "ovnfs")
		old := []byte("ovnfs v1.2.0")
		if err := os.WriteFile(exe, old, 0o755); err != nil {
			t.Fatal(err)
		}
		updated, err := update(context.Background(), s.Service(&key.PublicKey), exe, bi)
		if got, _ := os.ReadFile(exe); err != nil || updated || !bytes.Equal(got, old) {
			t.Fatalf("update to the older v1.1.0 = %v, %v", updated, err)
		}
	})

	for _, c := range []struct {
		name     string
		served   []byte
		manifest func(*signed.Manifest)
		signer   *rsa.PrivateKey
		missing  bool
		want     string // error; "" to update
	}{
		{name: "valid"},
		{name: "untrusted key", signer: other, want: "does not verify"},
		{name: "tampered bytes", served: tampered, want: "SHA-256"},
		{name: "missing manifest", missing: true, want: "answered 404"},
		{name: "other product", manifest: func(m *signed.Manifest) { m.Product = "omp" }, want: "not ovnfs"},
		{name: "older manifest replayed", manifest: func(m *signed.Manifest) { m.Version = "1.2.0" }, want: "not 1.3.0"},
		{name: "canary on stable", manifest: func(m *signed.Manifest) { m.Channel = "canary" }, want: "not stable"},
		{name: "no file for host target", manifest: func(m *signed.Manifest) { m.Files[0].Target = "web-wasm32" }, want: "lists no"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := releasetest.NewServer(t, "1.3.0")
			served := binary
			if c.served != nil {
				served = c.served
			}
			s.Publish(runtime.GOOS, runtime.GOARCH, served)
			m := releasetest.Manifest("1.3.0", entry)
			if c.manifest != nil {
				c.manifest(&m)
			}
			signer := key
			if c.signer != nil {
				signer = c.signer
			}
			if !c.missing {
				manifest, signature := releasetest.Sign(t, signer, m)
				s.PublishManifest("1.3.0", manifest, signature)
			}

			dir := t.TempDir()
			exe := filepath.Join(dir, "ovnfs")
			if runtime.GOOS == "windows" {
				exe += ".exe"
			}
			old := []byte("ovnfs v1.2.0")
			if err := os.WriteFile(exe, old, 0o755); err != nil {
				t.Fatal(err)
			}
			updated, err := update(context.Background(), s.Service(&key.PublicKey), exe, bi)
			got, readErr := os.ReadFile(exe)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if c.want == "" {
				if err != nil || !updated || !bytes.Equal(got, binary) {
					t.Fatalf("update = %v, %v; exe is the new release: %v", updated, err, bytes.Equal(got, binary))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || updated {
				t.Fatalf("update = %v, %v, want %q", updated, err, c.want)
			}
			if !bytes.Equal(got, old) {
				t.Fatal("update replaced the binary")
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 1 {
				t.Fatalf("update left %d entries in %s, want only the binary", len(entries), dir)
			}
		})
	}
}
