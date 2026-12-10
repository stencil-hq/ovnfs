package signed_test

import (
	"bytes"
	"crypto/rsa"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/release/releasetest"
	"github.com/stencil-hq/ovnfs/internal/release/signed"
)

func TestStencilKeyIsPinned(t *testing.T) {
	keys := signed.StencilKeys()
	if len(keys) != 1 || keys[0].N.BitLen() != 3072 || keys[0].E != 65537 {
		t.Fatalf("pinned keys: %d, want one RSA 3072 key", len(keys))
	}
}

// TestEncode pins the byte format other products and the installers match literally.
func TestEncode(t *testing.T) {
	m := releasetest.Manifest("1.2.3", signed.File{Name: "ovnfs-linux-amd64", Target: "linux-x86_64", Size: 5, SHA256: strings.Repeat("c", 64)})
	got, err := signed.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"v":1,"product":"ovnfs","version":"1.2.3","channel":"stable","commit":"` + strings.Repeat("ab", 20) +
		`","files":[{"name":"ovnfs-linux-amd64","target":"linux-x86_64","size":5,"sha256":"` + strings.Repeat("c", 64) + `"}]}`
	if string(got) != want {
		t.Fatalf("Encode = %s\nwant     %s", got, want)
	}
}

func TestVerify(t *testing.T) {
	key, other := releasetest.Key(t), releasetest.Key(t)
	entry := signed.File{Name: "ovnfs-linux-amd64", Target: "linux-x86_64", Size: 5, SHA256: strings.Repeat("c", 64)}
	manifest, signature := releasetest.Sign(t, key, releasetest.Manifest("1.2.3", entry))
	trusted := []*rsa.PublicKey{&other.PublicKey, &key.PublicKey}

	m, err := signed.Verify(manifest, signature, trusted)
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := m.File("ovnfs-linux-amd64", "linux-x86_64"); !ok || f != entry || m.Version != "1.2.3" {
		t.Fatalf("Verify = %+v", m)
	}

	tampered := bytes.Replace(manifest, []byte(`"size":5`), []byte(`"size":6`), 1)
	dupManifest, dupSig := releasetest.Sign(t, key, releasetest.Manifest("1.2.3", entry, entry))
	badManifest, badSig := releasetest.Sign(t, key, releasetest.Manifest("1.2.3", signed.File{Name: "x", Target: "linux-x86_64", Size: 5, SHA256: "C0FFEE"}))
	v0Manifest, v0Sig := releasetest.Sign(t, key, signed.Manifest{})
	for _, c := range []struct {
		name                string
		manifest, signature []byte
		keys                []*rsa.PublicKey
		want                string
	}{
		{"untrusted key", manifest, signature, []*rsa.PublicKey{&other.PublicKey}, "does not verify"},
		{"no keys", manifest, signature, nil, "does not verify"},
		{"tampered manifest", tampered, signature, trusted, "does not verify"},
		{"truncated signature", manifest, signature[:len(signature)-1], trusted, "does not verify"},
		{"no signature", manifest, nil, trusted, "signature size"},
		{"oversized manifest", make([]byte, signed.MaxManifest+1), signature, trusted, "manifest size"},
		{"duplicate file", dupManifest, dupSig, trusted, "twice"},
		{"invalid file", badManifest, badSig, trusted, "invalid file"},
		{"unknown format", v0Manifest, v0Sig, trusted, "format version"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := signed.Verify(c.manifest, c.signature, c.keys); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Verify err = %v, want %q", err, c.want)
			}
		})
	}
}
