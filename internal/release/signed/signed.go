// Package signed verifies Stencil build manifests: the release CI's signed
// statement of what a build is, which updaters trust instead of the build
// service's own answer.
//
// Every published build carries two web files on the build service, served at
// {origin}/web/<product>/<version>/<product>-build-manifest.txt and ….sig:
//
//   - the manifest, ASCII lines written once by CI, each ending in LF, fields
//     separated by one space:
//     product ovnfs
//     version 1.2.3
//     channel stable
//     source stencil-hq/ovnfs@<40 hex commit>
//     file <sha256 hex> <size> <target> <name>   (one per file of the build)
//   - its signature: RSA PKCS #1 v1.5 over SHA-256 of [Context] followed by the
//     manifest bytes, made with Stencil Labs' Cloud KMS signing key.
//
// Readers need product, version, channel and source exactly once and at least
// one file, in any order, and ignore lines with an unknown key. The format is
// shared with every product the build service publishes (omp's
// packages/coding-agent/src/cli/build-manifest.ts is the reference).
package signed

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Context prefixes every signed message, so a manifest signature can never
// stand for another kind of signature made with the same key. It carries the
// format version.
const Context = "stencil.build-manifest.v1\n"

// MaxManifest bounds an accepted manifest: a build lists a handful of files.
const MaxManifest = 64 << 10

// MaxSignature bounds an accepted signature (RSA 4096 is 512 bytes).
const MaxSignature = 1024

// StencilPEM is the public key (SPKI PEM) of Stencil Labs, Inc.'s Cloud KMS
// signing key (projects/stencil-base/locations/us/keyRings/codesign/
// cryptoKeys/stencil-labs-authenticode, RSA 3072). release.yml checks CI's
// signature against this same file with openssl. A rotation adds the new key a
// release before CI signs with it.
//
//go:embed stencil-release.pem
var StencilPEM []byte

var stencilKeys = func() []*rsa.PublicKey {
	keys, err := ParseKeys(StencilPEM)
	if err != nil {
		panic(err)
	}
	return keys
}()

// StencilKeys returns the pinned release keys; callers may not modify them.
func StencilKeys() []*rsa.PublicKey { return stencilKeys }

// ParseKeys parses every PUBLIC KEY block of data as an RSA public key.
func ParseKeys(data []byte) ([]*rsa.PublicKey, error) {
	var keys []*rsa.PublicKey
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "PUBLIC KEY" {
			return nil, fmt.Errorf("unexpected PEM block %q", block.Type)
		}
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		rsaKey, ok := key.(*rsa.PublicKey)
		if !ok {
			return nil, fmt.Errorf("release key is a %T, not RSA", key)
		}
		keys = append(keys, rsaKey)
	}
	if len(keys) == 0 {
		return nil, errors.New("no PUBLIC KEY block")
	}
	return keys, nil
}

// File is one file of a signed build.
type File struct {
	SHA256 string // lowercase hex
	Size   int64
	Target string // build service target: <platform>-<arch>, e.g. linux-x86_64
	Name   string
}

// Manifest is a signed build's description.
type Manifest struct {
	Product string
	Version string
	Channel string // stable or canary
	Source  string // <owner>/<repo>@<40 lowercase hex commit> the build was made from
	Files   []File
}

// Names are the build service file names of product's manifest and signature.
func Names(product string) (manifest, signature string) {
	manifest = product + "-build-manifest.txt"
	return manifest, manifest + ".sig"
}

// Message is what a signature of manifest covers: [Context], then manifest.
func Message(manifest []byte) []byte {
	return append([]byte(Context), manifest...)
}

// Encode writes m as the bytes CI signs, its lines in the documented order.
// It does not validate m; [Verify] does.
func Encode(m Manifest) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "product %s\nversion %s\nchannel %s\nsource %s\n", m.Product, m.Version, m.Channel, m.Source)
	for _, f := range m.Files {
		fmt.Fprintf(&b, "file %s %d %s %s\n", f.SHA256, f.Size, f.Target, f.Name)
	}
	return b.Bytes()
}

var (
	semver    = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	productID = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	fileName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	target    = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9_]+)+$`)
	source    = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+@[0-9a-f]{40}$`)
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	size      = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)
)

// MaxSize is the largest file size a manifest may state: 2^53-1, the largest
// integer every reader (JavaScript's included) holds exactly.
const MaxSize = 1<<53 - 1

// Verify checks signature over manifest against keys, then parses the manifest.
// It fails when a size is out of bounds, no key verifies the signature, or the
// signed bytes are not a well-formed manifest. It says nothing yet about which
// product, version or file the caller asked for.
func Verify(manifest, signature []byte, keys []*rsa.PublicKey) (Manifest, error) {
	if len(manifest) == 0 || len(manifest) > MaxManifest {
		return Manifest{}, fmt.Errorf("manifest size %d is out of bounds", len(manifest))
	}
	if len(signature) == 0 || len(signature) > MaxSignature {
		return Manifest{}, fmt.Errorf("signature size %d is out of bounds", len(signature))
	}
	digest := sha256.Sum256(Message(manifest))
	trusted := false
	for _, key := range keys {
		if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) == nil {
			trusted = true
			break
		}
	}
	if !trusted {
		return Manifest{}, errors.New("manifest signature does not verify with a trusted release key")
	}
	return Parse(manifest)
}

// Parse reads manifest bytes; callers must have verified their signature.
func Parse(data []byte) (Manifest, error) {
	for _, c := range data {
		if (c < 0x20 || c > 0x7e) && c != '\n' {
			return Manifest{}, errors.New("manifest is not printable ASCII lines")
		}
	}
	text, ok := strings.CutSuffix(string(data), "\n")
	if !ok {
		return Manifest{}, errors.New("manifest does not end with a line feed")
	}
	var m Manifest
	singles := map[string]*string{"product": &m.Product, "version": &m.Version, "channel": &m.Channel, "source": &m.Source}
	seen := map[string]bool{}
	names := map[string]bool{}
	for line := range strings.SplitSeq(text, "\n") {
		fields := strings.Split(line, " ")
		// An empty field is an empty line or a leading, trailing or doubled space.
		if slices.Contains(fields, "") {
			return Manifest{}, fmt.Errorf("manifest line %q is malformed", line)
		}
		key, args := fields[0], fields[1:]
		if field, ok := singles[key]; ok {
			if len(args) != 1 {
				return Manifest{}, fmt.Errorf("manifest line %q is malformed", line)
			}
			if seen[key] {
				return Manifest{}, fmt.Errorf("manifest has two %s lines", key)
			}
			seen[key] = true
			*field = args[0]
			continue
		}
		if key != "file" {
			continue // a later addition to the format
		}
		if len(args) != 4 || !sha256Hex.MatchString(args[0]) || !size.MatchString(args[1]) || !target.MatchString(args[2]) || !fileName.MatchString(args[3]) {
			return Manifest{}, fmt.Errorf("manifest line %q is malformed", line)
		}
		n, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil || n > MaxSize {
			return Manifest{}, fmt.Errorf("manifest line %q is malformed", line)
		}
		if names[args[3]] {
			return Manifest{}, fmt.Errorf("manifest lists %s twice", args[3])
		}
		names[args[3]] = true
		m.Files = append(m.Files, File{SHA256: args[0], Size: n, Target: args[2], Name: args[3]})
	}
	switch {
	case len(seen) != len(singles):
		return Manifest{}, errors.New("manifest lacks a product, version, channel or source line")
	case !productID.MatchString(m.Product):
		return Manifest{}, errors.New("manifest has no valid product")
	case !semver.MatchString(m.Version):
		return Manifest{}, errors.New("manifest has no valid version")
	case m.Channel != "stable" && m.Channel != "canary":
		return Manifest{}, errors.New("manifest has no valid channel")
	case !source.MatchString(m.Source):
		return Manifest{}, errors.New("manifest has no valid source")
	case len(m.Files) == 0:
		return Manifest{}, errors.New("manifest lists no files")
	}
	return m, nil
}

// File returns the entry named name for target, if m lists one.
func (m Manifest) File(name, target string) (File, bool) {
	for _, f := range m.Files {
		if f.Name == name && f.Target == target {
			return f, true
		}
	}
	return File{}, false
}
