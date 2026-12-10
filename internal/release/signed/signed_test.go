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

var (
	sum    = strings.Repeat("c", 64)
	source = "stencil-hq/ovnfs@" + strings.Repeat("ab", 20)
	header = "product ovnfs\nversion 1.2.3\nchannel stable\nsource " + source + "\n"
	line   = "file " + sum + " 5 linux-x86_64 ovnfs-linux-amd64\n"
)

// TestEncode pins the byte format other products and the installers read.
func TestEncode(t *testing.T) {
	m := releasetest.Manifest("1.2.3", signed.File{SHA256: sum, Size: 5, Target: "linux-x86_64", Name: "ovnfs-linux-amd64"})
	if got := string(signed.Encode(m)); got != header+line {
		t.Fatalf("Encode = %q\nwant     %q", got, header+line)
	}
}

func TestVerify(t *testing.T) {
	key, other := releasetest.Key(t), releasetest.Key(t)
	trusted := []*rsa.PublicKey{&other.PublicKey, &key.PublicKey}
	manifest := []byte(header + line)
	signature := releasetest.SignBytes(t, key, manifest)

	m, err := signed.Verify(manifest, signature, trusted)
	if err != nil {
		t.Fatal(err)
	}
	want := signed.File{SHA256: sum, Size: 5, Target: "linux-x86_64", Name: "ovnfs-linux-amd64"}
	if f, ok := m.File("ovnfs-linux-amd64", "linux-x86_64"); !ok || f != want || m.Product != "ovnfs" || m.Version != "1.2.3" || m.Channel != "stable" || m.Source != source {
		t.Fatalf("Verify = %+v", m)
	}

	tampered := bytes.Replace(manifest, []byte(" 5 "), []byte(" 6 "), 1)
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
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := signed.Verify(c.manifest, c.signature, c.keys); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Verify err = %v, want %q", err, c.want)
			}
		})
	}
}

// TestParse feeds signed bytes the grammar must accept or reject.
func TestParse(t *testing.T) {
	other := "file " + strings.Repeat("d", 64) + " 7 macos-arm64 ovnfs-darwin-arm64\n"
	for _, c := range []struct {
		name, manifest string
		want           string // error; "" to accept
	}{
		{"any line order", line + "source " + source + "\nchannel stable\n" + other + "version 1.2.3\nproduct ovnfs\n", ""},
		{"unknown key ignored", header + "built 2026-12-10 by ci\n" + line + "x\n", ""},
		{"canary", strings.Replace(header, "stable", "canary", 1) + line, ""},
		{"prerelease version", strings.Replace(header, "1.2.3", "1.2.3-rc.1+b5", 1) + line, ""},
		{"no final line feed", strings.TrimSuffix(header+line, "\n"), "line feed"},
		{"CRLF", strings.ReplaceAll(header+line, "\n", "\r\n"), "ASCII"},
		{"tab", strings.Replace(header+line, "product ovnfs", "product\tovnfs", 1), "ASCII"},
		{"non-ASCII", header + line + "note caf\xc3\xa9\n", "ASCII"},
		{"empty line", header + "\n" + line, "malformed"},
		{"doubled space", strings.Replace(header+line, "product ovnfs", "product  ovnfs", 1), "malformed"},
		{"trailing space", strings.Replace(header+line, "channel stable", "channel stable ", 1), "malformed"},
		{"leading space", " " + header + line, "malformed"},
		{"duplicate product", header + "product ovnfs\n" + line, "two product"},
		{"duplicate version", header + "version 1.2.3\n" + line, "two version"},
		{"duplicate channel", header + "channel stable\n" + line, "two channel"},
		{"duplicate source", header + "source " + source + "\n" + line, "two source"},
		{"missing product", strings.Replace(header, "product ovnfs\n", "", 1) + line, "lacks"},
		{"missing version", strings.Replace(header, "version 1.2.3\n", "", 1) + line, "lacks"},
		{"missing channel", strings.Replace(header, "channel stable\n", "", 1) + line, "lacks"},
		{"missing source", strings.Replace(header, "source "+source+"\n", "", 1) + line, "lacks"},
		{"no files", header, "no files"},
		{"duplicate file name", header + line + strings.Replace(line, "linux-x86_64", "linux-arm64", 1), "twice"},
		{"two product values", strings.Replace(header, "product ovnfs", "product ovnfs omp", 1) + line, "malformed"},
		{"product without value", strings.Replace(header, "product ovnfs", "product", 1) + line, "malformed"},
		{"invalid product", strings.Replace(header, "product ovnfs", "product Ovnfs", 1) + line, "product"},
		{"invalid version", strings.Replace(header, "1.2.3", "v1.2.3", 1) + line, "version"},
		{"invalid channel", strings.Replace(header, "stable", "beta", 1) + line, "channel"},
		{"source without commit", strings.Replace(header, source, "stencil-hq/ovnfs", 1) + line, "source"},
		{"short commit", strings.Replace(header, source, "stencil-hq/ovnfs@abc", 1) + line, "source"},
		{"uppercase sha256", header + strings.Replace(line, sum, strings.ToUpper(sum), 1), "malformed"},
		{"zero size", header + strings.Replace(line, " 5 ", " 0 ", 1), "malformed"},
		{"leading zero size", header + strings.Replace(line, " 5 ", " 05 ", 1), "malformed"},
		{"negative size", header + strings.Replace(line, " 5 ", " -5 ", 1), "malformed"},
		{"oversized size", header + strings.Replace(line, " 5 ", " 99999999999999999999 ", 1), "malformed"},
		{"size above 2^53-1", header + strings.Replace(line, " 5 ", " 9007199254740992 ", 1), "malformed"},
		{"size of 2^53-1", header + strings.Replace(line, " 5 ", " 9007199254740991 ", 1), ""},
		{"17-digit size", header + strings.Replace(line, " 5 ", " 10000000000000000 ", 1), "malformed"},
		{"invalid target", header + strings.Replace(line, "linux-x86_64", "linux", 1), "malformed"},
		{"invalid name", header + strings.Replace(line, "ovnfs-linux-amd64", ".ovnfs", 1), "malformed"},
		{"file missing name", header + strings.Replace(line, " ovnfs-linux-amd64", "", 1), "malformed"},
		{"file extra field", header + strings.Replace(line, "\n", " x\n", 1), "malformed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := signed.Parse([]byte(c.manifest))
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Parse err = %v, want %q", err, c.want)
			}
		})
	}
}
