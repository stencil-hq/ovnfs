// Package release finds ovnfs release binaries on Stencil's build service,
// where release.yml publishes them (see the upload command beside this
// package). The installers, `ovnfs update` and `ovnfs send` download from there.
//
//	bin, err := release.Stencil().Find(ctx, "", runtime.GOOS, runtime.GOARCH) // the latest, as signed
//	exe, err := bin.Fetch(ctx)                                                // checked against the signed SHA-256
package release

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/stencil-hq/ovnfs/internal/release/signed"
)

// Product is the build service product ovnfs is published as.
const Product = "ovnfs"

// URL is the build service origin: OVNFS_BUILD_URL, else https://build.stencil.so.
func URL() string {
	if u := strings.TrimRight(os.Getenv("OVNFS_BUILD_URL"), "/"); u != "" {
		return u
	}
	return "https://build.stencil.so"
}

// tagPattern matches a release tag, as opposed to a development build's
// pseudo-version or "(devel)".
var tagPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// IsTag reports whether version names a release (vX.Y.Z).
func IsTag(version string) bool { return tagPattern.MatchString(version) }

// Compare orders release tags a and b (vX.Y.Z, see [IsTag]) by version: -1 when
// a is older, 0 when equal, +1 when newer.
func Compare(a, b string) int {
	pa, pb := strings.Split(a[1:], "."), strings.Split(b[1:], ".")
	for i := range pa {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// Platform is a GOOS/GOARCH pair.
type Platform struct{ OS, Arch string }

// Target is where a platform's binary lives on the build service.
type Target struct {
	Platform string // build service platform: macos, linux or windows
	Arch     string // build service architecture: x86_64 or arm64
	Name     string // published file name, e.g. ovnfs-darwin-arm64
}

// Target is the build service target of t's binary, e.g. macos-arm64.
func (t Target) Target() string { return t.Platform + "-" + t.Arch }

// Targets are every platform a release ships a binary for (.goreleaser.yaml
// builds the same set).
var Targets = map[Platform]Target{
	{"darwin", "amd64"}:  {"macos", "x86_64", "ovnfs-darwin-amd64"},
	{"darwin", "arm64"}:  {"macos", "arm64", "ovnfs-darwin-arm64"},
	{"linux", "amd64"}:   {"linux", "x86_64", "ovnfs-linux-amd64"},
	{"linux", "arm64"}:   {"linux", "arm64", "ovnfs-linux-arm64"},
	{"windows", "amd64"}: {"windows", "x86_64", "ovnfs-windows-amd64.exe"},
	{"windows", "arm64"}: {"windows", "arm64", "ovnfs-windows-arm64.exe"},
}

// Binary is one published ovnfs binary, as its release's signed manifest
// describes it.
type Binary struct {
	Tag    string // release tag, vX.Y.Z
	Size   int64  // signed
	SHA256 string // signed, lowercase hex
	URL    string // presigned download, valid for minutes
}

// Service is a build service and the keys whose signature its builds'
// manifests must carry.
type Service struct {
	Origin string           // e.g. https://build.stencil.so
	Keys   []*rsa.PublicKey // trusted release keys
}

// Stencil is the build service at [URL], trusting only Stencil's pinned release keys.
func Stencil() Service { return Service{Origin: URL(), Keys: signed.StencilKeys()} }

// Find asks the service for the binary of release tag ("" for the latest
// stable release) for goos/goarch, then takes its size and SHA-256 from the
// release's signed manifest, never from the service's answer. It fails for a
// platform no release ships, a tag or platform the service has no build of
// (404), an answer that does not name the platform's release binary, and a
// release without a manifest signed by one of s.Keys for ovnfs at the answered
// (and requested) version, on the stable channel for the latest, that lists
// the binary for the platform's target.
func (s Service) Find(ctx context.Context, tag, goos, goarch string) (Binary, error) {
	t, ok := Targets[Platform{goos, goarch}]
	if !ok {
		return Binary{}, fmt.Errorf("no ovnfs release for %s/%s", goos, goarch)
	}
	route := "latest/" + t.Target() + "?channel=stable"
	if tag != "" {
		route = "versions/" + url.PathEscape(strings.TrimPrefix(tag, "v")) + "/" + t.Target()
	}
	u := s.Origin + "/api/products/" + Product + "/" + route
	body, status, err := get(ctx, u, 1<<20)
	if err != nil {
		return Binary{}, fmt.Errorf("finding the ovnfs release: %w", err)
	}
	if status != http.StatusOK {
		return Binary{}, fmt.Errorf("finding the ovnfs release: %s answered %d %s", u, status, bytes.TrimSpace(body))
	}
	var answer struct {
		Build struct {
			Version string `json:"version"`
		} `json:"build"`
		File struct {
			Name string `json:"name"`
		} `json:"file"`
		Download string `json:"download"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return Binary{}, fmt.Errorf("finding the ovnfs release: %s: %w", u, err)
	}
	version := answer.Build.Version
	if !IsTag("v"+version) || answer.File.Name != t.Name || answer.Download == "" {
		return Binary{}, fmt.Errorf("finding the ovnfs release: unexpected answer from %s: %s", u, body)
	}
	if tag != "" && version != strings.TrimPrefix(tag, "v") {
		return Binary{}, fmt.Errorf("finding ovnfs %s: %s answered version %s", tag, u, version)
	}
	f, err := s.signedFile(ctx, version, t, tag == "")
	if err != nil {
		return Binary{}, fmt.Errorf("ovnfs v%s has no valid release signature for %s (%s); refusing it: %w", version, t.Name, t.Target(), err)
	}
	return Binary{Tag: "v" + version, Size: f.Size, SHA256: f.SHA256, URL: answer.Download}, nil
}

// ErrNoManifest is the error of [Service.Manifest] for a release the service
// has no manifest of (404).
var ErrNoManifest = errors.New("no signed build manifest")

// Manifest fetches the signed manifest of ovnfs version (X.Y.Z) from the
// service and checks it against s.Keys and that it describes that version.
func (s Service) Manifest(ctx context.Context, version string) (signed.Manifest, error) {
	base := s.Origin + "/web/" + Product + "/" + url.PathEscape(version) + "/"
	manifestName, signatureName := signed.Names(Product)
	manifest, err := fetchWeb(ctx, base+manifestName, signed.MaxManifest)
	if err != nil {
		return signed.Manifest{}, err
	}
	signature, err := fetchWeb(ctx, base+signatureName, signed.MaxSignature)
	if err != nil {
		return signed.Manifest{}, err
	}
	m, err := signed.Verify(manifest, signature, s.Keys)
	if err != nil {
		return signed.Manifest{}, err
	}
	switch {
	case m.Product != Product:
		return signed.Manifest{}, fmt.Errorf("the manifest is for %s, not %s", m.Product, Product)
	case m.Version != version:
		return signed.Manifest{}, fmt.Errorf("the manifest is for version %s, not %s", m.Version, version)
	}
	return m, nil
}

// signedFile returns the entry for t's binary of the signed manifest of ovnfs
// version; stable requires the stable channel.
func (s Service) signedFile(ctx context.Context, version string, t Target, stable bool) (signed.File, error) {
	m, err := s.Manifest(ctx, version)
	if err != nil {
		return signed.File{}, err
	}
	switch {
	case stable && m.Channel != "stable":
		return signed.File{}, fmt.Errorf("the manifest is for the %s channel, not stable", m.Channel)
	}
	f, ok := m.File(t.Name, t.Target())
	if !ok {
		return signed.File{}, fmt.Errorf("the manifest lists no %s for %s", t.Name, t.Target())
	}
	return f, nil
}

// fetchWeb downloads a web file of at most limit bytes.
func fetchWeb(ctx context.Context, u string, limit int64) ([]byte, error) {
	body, status, err := get(ctx, u, limit+1)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s answered 404", ErrNoManifest, u)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", u, status)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", u, limit)
	}
	return body, nil
}

// get fetches u, reading at most limit bytes of the answer.
func get(ctx context.Context, u string, limit int64) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, 0, err
	}
	return body, resp.StatusCode, nil
}

// Fetch downloads b, failing unless it has b's size and SHA-256.
func (b Binary) Fetch(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// Drop the *url.Error wrapper, which quotes the long presigned URL.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return nil, fmt.Errorf("downloading ovnfs %s: %w", b.Tag, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading ovnfs %s: %s", b.Tag, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, b.Size+1))
	if err != nil {
		return nil, fmt.Errorf("downloading ovnfs %s: %w", b.Tag, err)
	}
	if int64(len(data)) != b.Size {
		return nil, fmt.Errorf("downloading ovnfs %s: got %d bytes, expected %d", b.Tag, len(data), b.Size)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != b.SHA256 {
		return nil, fmt.Errorf("downloading ovnfs %s: SHA-256 %x, expected %s", b.Tag, sum, b.SHA256)
	}
	return data, nil
}
