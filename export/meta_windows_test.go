package export

import (
	"testing"

	"github.com/stencil-hq/ovnfs/ntinfo"
)

func TestDirectoryLinkAfterTargetRemoval(t *testing.T) {
	n := newMetadataTestFS(t)
	if err := n.MkdirAll("co/target", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := n.Symlink("target", "co/link"); err != nil {
		t.Fatal(err)
	}
	if err := n.Remove("co/target"); err != nil {
		t.Fatal(err)
	}
	info, err := n.Lstat("co/link")
	if err != nil {
		t.Fatal(err)
	}
	if got := ntinfo.Attributes(info); got != 0x410 {
		t.Errorf("lstat link attributes = %#x, want directory reparse point", got)
	}
	entries, err := n.ReadDir("co")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "link" {
			if got := ntinfo.Attributes(entry); got != 0x410 {
				t.Errorf("listed link attributes = %#x, want directory reparse point", got)
			}
			return
		}
	}
	t.Fatal("dangling link missing from listing")
}
