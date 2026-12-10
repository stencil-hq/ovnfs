package release_test

import (
	"bytes"
	"context"
	"crypto/rsa"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/release"
	"github.com/stencil-hq/ovnfs/internal/release/releasetest"
	"github.com/stencil-hq/ovnfs/internal/release/signed"
)

// TestFind serves build 1.3.0 and checks that Find hands out a binary only
// when its signed manifest matches, and only with the signed size and SHA-256.
func TestFind(t *testing.T) {
	key, other := releasetest.Key(t), releasetest.Key(t)
	binary := []byte("ovnfs 1.3.0 for linux/amd64")
	entry := releasetest.Entry("linux", "amd64", binary)
	ctx := context.Background()

	for _, c := range []struct {
		name     string
		tag      string // requested; "" for the latest
		served   []byte // the binary the service hands out
		manifest func(*signed.Manifest)
		signer   *rsa.PrivateKey
		missing  bool // no manifest published
		find     string
		fetch    string // error of Fetch when Find succeeds
	}{
		{name: "valid latest"},
		{name: "valid tag", tag: "v1.3.0"},
		{name: "canary build by tag", tag: "v1.3.0", manifest: func(m *signed.Manifest) { m.Channel = "canary" }},
		{name: "untrusted key", signer: other, find: "does not verify"},
		{name: "tampered binary", served: []byte("ovnfs 1.3.0 for linux/amd64, but evil"), fetch: "expected 27"},
		{name: "same size tampered binary", served: []byte("ovnfs 1.3.0 for linux/AMD64"), fetch: "SHA-256"},
		{name: "missing manifest", missing: true, find: "answered 404"},
		{name: "other product", manifest: func(m *signed.Manifest) { m.Product = "omp" }, find: "for omp, not ovnfs"},
		{name: "older manifest replayed", manifest: func(m *signed.Manifest) { m.Version = "1.2.0" }, find: "for version 1.2.0, not 1.3.0"},
		{name: "canary on stable", manifest: func(m *signed.Manifest) { m.Channel = "canary" }, find: "canary channel, not stable"},
		{name: "no file for host target", manifest: func(m *signed.Manifest) { m.Files[0].Target = "linux-arm64" }, find: "lists no ovnfs-linux-amd64 for linux-x86_64"},
		{name: "no file named for host", manifest: func(m *signed.Manifest) { m.Files[0].Name = "ovnfs-linux-amd64-musl" }, find: "lists no ovnfs-linux-amd64"},
		{name: "tag answered with another version", tag: "v1.2.0", find: "answered version 1.3.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := releasetest.NewServer(t, "1.3.0")
			served := binary
			if c.served != nil {
				served = c.served
			}
			s.Publish("linux", "amd64", served)
			m := releasetest.Manifest("1.3.0", entry, releasetest.Entry("darwin", "arm64", []byte("mac")))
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

			bin, err := s.Service(&key.PublicKey).Find(ctx, c.tag, "linux", "amd64")
			if c.find != "" {
				if err == nil || !strings.Contains(err.Error(), c.find) {
					t.Fatalf("Find err = %v, want %q", err, c.find)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if bin.Tag != "v1.3.0" || bin.Size != entry.Size || bin.SHA256 != entry.SHA256 {
				t.Fatalf("Find = %+v, want the signed %+v", bin, entry)
			}
			data, err := bin.Fetch(ctx)
			if c.fetch != "" {
				if err == nil || !strings.Contains(err.Error(), c.fetch) {
					t.Fatalf("Fetch err = %v, want %q", err, c.fetch)
				}
				return
			}
			if err != nil || !bytes.Equal(data, binary) {
				t.Fatalf("Fetch = %q, %v", data, err)
			}
		})
	}
}

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v1.9.0", "v1.10.0", -1},
		{"v2.0.0", "v1.99.99", 1},
		{"v0.13.1", "v0.13.1", 0},
		{"v0.13.1", "v0.13.10", -1},
	} {
		if got := release.Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestStencilTrustsOnlyThePinnedKey: a manifest signed with any other key
// fails under the default service.
func TestStencilTrustsOnlyThePinnedKey(t *testing.T) {
	key := releasetest.Key(t)
	s := releasetest.NewServer(t, "1.3.0")
	binary := []byte("ovnfs")
	s.Publish("linux", "amd64", binary)
	manifest, signature := releasetest.Sign(t, key, releasetest.Manifest("1.3.0", releasetest.Entry("linux", "amd64", binary)))
	s.PublishManifest("1.3.0", manifest, signature)
	t.Setenv("OVNFS_BUILD_URL", s.URL+"/")
	if _, err := release.Stencil().Find(context.Background(), "", "linux", "amd64"); err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("Find err = %v, want an untrusted signature", err)
	}
}
