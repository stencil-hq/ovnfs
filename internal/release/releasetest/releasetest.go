// Package releasetest fakes the build service for tests of code that installs
// ovnfs releases: it answers binary queries, serves signed manifests made with
// a test key, and serves the binaries.
package releasetest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/internal/release"
	"github.com/stencil-hq/ovnfs/internal/release/signed"
)

// Key generates an RSA key to sign test manifests with.
func Key(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// Manifest is a stable ovnfs manifest of version listing files.
func Manifest(version string, files ...signed.File) signed.Manifest {
	return signed.Manifest{Product: release.Product, Version: version, Channel: "stable", Source: "stencil-hq/ovnfs@" + strings.Repeat("ab", 20), Files: files}
}

// Entry is the manifest entry of data as the goos/goarch release binary.
func Entry(goos, goarch string, data []byte) signed.File {
	t := release.Targets[release.Platform{OS: goos, Arch: goarch}]
	sum := sha256.Sum256(data)
	return signed.File{Name: t.Name, Target: t.Target(), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
}

// Sign encodes m and signs it with key as CI does.
func Sign(t testing.TB, key *rsa.PrivateKey, m signed.Manifest) (manifest, signature []byte) {
	t.Helper()
	manifest = signed.Encode(m)
	return manifest, SignBytes(t, key, manifest)
}

// SignBytes signs manifest bytes with key as CI does, well-formed or not.
func SignBytes(t testing.TB, key *rsa.PrivateKey, manifest []byte) []byte {
	t.Helper()
	digest := sha256.Sum256(signed.Message(manifest))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signature
}

// Server is a fake build service. It answers every binary query with build
// Version and the queried target's file, downloadable at /download/<name>, and
// serves Files by path, answering 404 for any other.
type Server struct {
	*httptest.Server
	Version string
	Files   map[string][]byte
}

// NewServer starts a Server answering version, closed when t ends.
func NewServer(t testing.TB, version string) *Server {
	s := &Server{Version: version, Files: map[string][]byte{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, "/api/products/"+release.Product+"/"); ok {
		target := rest[strings.LastIndexByte(rest, '/')+1:]
		for _, t := range release.Targets {
			if t.Target() == target {
				// The service's own size and checksum are not to be trusted.
				answer := map[string]any{
					"build":    map[string]any{"version": s.Version},
					"file":     map[string]any{"name": t.Name, "size": 1, "sha256": strings.Repeat("0", 64)},
					"download": s.URL + "/download/" + t.Name,
				}
				json.NewEncoder(w).Encode(answer)
				return
			}
		}
	}
	body, ok := s.Files[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Write(body)
}

// Publish serves data as the goos/goarch binary.
func (s *Server) Publish(goos, goarch string, data []byte) {
	s.Files["/download/"+release.Targets[release.Platform{OS: goos, Arch: goarch}].Name] = data
}

// PublishManifest serves manifest and signature as those of version.
func (s *Server) PublishManifest(version string, manifest, signature []byte) {
	m, sig := signed.Names(release.Product)
	base := "/web/" + release.Product + "/" + version + "/"
	s.Files[base+m], s.Files[base+sig] = manifest, signature
}

// Service is the service at s trusting keys.
func (s *Server) Service(keys ...*rsa.PublicKey) release.Service {
	return release.Service{Origin: s.URL, Keys: keys}
}
