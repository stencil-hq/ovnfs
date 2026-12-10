// Package signed verifies Stencil build manifests: the release CI's signed
// statement of what a build is, which updaters trust instead of the build
// service's own answer.
//
// Every published build carries two web files on the build service, served at
// {origin}/web/<product>/<version>/<product>-build-manifest.json and ….sig:
//
//   - the manifest, compact UTF-8 JSON written once by CI and never re-encoded:
//     {"v":1,"product":"ovnfs","version":"1.2.3","channel":"stable","commit":"<40 hex>",
//     "files":[{"name":"ovnfs-linux-amd64","target":"linux-x86_64","size":123,"sha256":"<64 hex>"},…]};
//   - its signature: RSA PKCS #1 v1.5 over SHA-256 of [Context] followed by the
//     manifest bytes, made with Stencil Labs' Cloud KMS signing key.
//
// The format is shared with every product the build service publishes (omp's
// packages/coding-agent/src/cli/build-manifest.ts is the reference).
package signed

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"unicode/utf8"
)

// Context prefixes every signed message, so a manifest signature can never
// stand for another kind of signature made with the same key.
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
	Name   string `json:"name"`
	Target string `json:"target"` // build service target: <platform>-<arch>, e.g. linux-x86_64
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"` // lowercase hex
}

// Manifest is a signed build's description; the field order is the byte
// format's key order.
type Manifest struct {
	V       int    `json:"v"`
	Product string `json:"product"`
	Version string `json:"version"`
	Channel string `json:"channel"` // stable or canary
	Commit  string `json:"commit"`  // the release's commit, 40 lowercase hex
	Files   []File `json:"files"`
}

// Names are the build service file names of product's manifest and signature.
func Names(product string) (manifest, signature string) {
	manifest = product + "-build-manifest.json"
	return manifest, manifest + ".sig"
}

// Message is what a signature of manifest covers: [Context], then manifest.
func Message(manifest []byte) []byte {
	return append([]byte(Context), manifest...)
}

// Encode writes m as the bytes CI signs: compact JSON in the documented key
// order, with no HTML escaping.
func Encode(m Manifest) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

var (
	semver    = regexp.MustCompile(`^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	productID = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	fileName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	target    = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9_]+)+$`)
	commit    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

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
	return parse(manifest)
}

func parse(data []byte) (Manifest, error) {
	var m Manifest
	if !utf8.Valid(data) || json.Unmarshal(data, &m) != nil {
		return Manifest{}, errors.New("manifest is not UTF-8 JSON in the manifest format")
	}
	switch {
	case m.V != 1:
		return Manifest{}, errors.New("manifest has an unsupported format version")
	case !productID.MatchString(m.Product):
		return Manifest{}, errors.New("manifest has no valid product")
	case !semver.MatchString(m.Version):
		return Manifest{}, errors.New("manifest has no valid version")
	case m.Channel != "stable" && m.Channel != "canary":
		return Manifest{}, errors.New("manifest has no valid channel")
	case !commit.MatchString(m.Commit):
		return Manifest{}, errors.New("manifest has no valid commit")
	case len(m.Files) == 0:
		return Manifest{}, errors.New("manifest lists no files")
	}
	names := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		if !fileName.MatchString(f.Name) || !target.MatchString(f.Target) || f.Size <= 0 || !sha256Hex.MatchString(f.SHA256) {
			return Manifest{}, errors.New("manifest lists an invalid file")
		}
		if names[f.Name] {
			return Manifest{}, errors.New("manifest lists a file twice")
		}
		names[f.Name] = true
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
