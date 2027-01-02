package checkout

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stencil-hq/ovnfs/git"
)

// TestCheckoutEOLMatchesGit checks checkoutEOL and worktree against git's own
// checkout, over the attributes and the core.autocrlf and core.eol settings
// that decide line endings, for text, binary and mixed content.
func TestCheckoutEOLMatchesGit(t *testing.T) {
	isolateGit(t)
	contents := map[string]string{"lf": "a\nb\n", "mixed": "a\r\nb\n", "lonecr": "a\rb\n", "binary": "a\x00\nb\n", "noeol": "abc", "empty": ""}
	attrs := map[string]string{
		"plain": "", "text": "text", "binary": "-text", "auto": "text=auto",
		"eolcrlf": "eol=crlf", "eollf": "eol=lf", "autocrlf": "text=auto eol=crlf", "autolf": "text=auto eol=lf",
		"textlf": "text eol=lf", "crlf": "crlf", "nocrlf": "-crlf", "input": "crlf=input",
		"inputcrlf": "crlf=input eol=crlf", "binarycrlf": "-text eol=crlf",
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "config", "core.autocrlf", "false")
	var gitattributes strings.Builder
	for d, a := range attrs {
		if a != "" {
			fmt.Fprintf(&gitattributes, "%s/* %s\n", d, a)
		}
		for name, data := range contents {
			write(t, filepath.Join(dir, d, name), data)
		}
	}
	gitRun(t, dir, "add", "--all")
	gitRun(t, dir, "commit", "-qm", "blobs as written")
	write(t, filepath.Join(dir, ".gitattributes"), gitattributes.String())
	gitRun(t, dir, "add", ".gitattributes")
	gitRun(t, dir, "commit", "-qm", "attributes")

	for _, eol := range []string{"", "lf", "crlf", "native"} {
		if eol != "" {
			gitRun(t, dir, "config", "core.eol", eol)
		}
		for _, autocrlf := range []string{"false", "true", "input", "00", "Yes"} {
			gitRun(t, dir, "config", "core.autocrlf", autocrlf)
			for d := range attrs {
				if err := os.RemoveAll(filepath.Join(dir, d)); err != nil {
					t.Fatal(err)
				}
			}
			gitRun(t, dir, "checkout", "--", ".")
			repo, err := git.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			conv, err := repo.Conversion(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			check, err := repo.Attributes(conversionAttrs, git.AttributeOptions{Source: "HEAD"})
			if err != nil {
				t.Fatal(err)
			}
			for d := range attrs {
				for name, data := range contents {
					p := d + "/" + name
					values, err := check.Check(p)
					if err != nil {
						t.Fatal(err)
					}
					o, ok := checkoutEOL(values, conv)
					want, err := os.ReadFile(filepath.Join(dir, d, name))
					if err != nil {
						t.Fatal(err)
					}
					if got := o.worktree([]byte(data)); !ok || string(got) != string(want) {
						t.Errorf("core.eol=%q core.autocrlf=%s, %s (%q): checkout writes %q, ok %v; git writes %q", eol, autocrlf, p, attrs[d], got, ok, want)
					}
				}
			}
		}
	}
}
