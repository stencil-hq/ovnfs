package base

import (
	"os"
	"syscall"
)

// locator finds the view path of a State identity, an inode of the state
// volume. Linux maps no inode back to a path without privileges, so it is a
// [memo] of the identities the snapshot handed out, which a frontend that
// names files by id (FUSE node ids, NFS handles) resolves through.
type locator struct {
	memo memo
}

// seen remembers that the entry info describes, with a State identity, was
// looked up at view path p.
func (l *locator) seen(info os.FileInfo, p string) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		dir, name := splitView(p)
		l.memo.put(st.Ino, dir, name)
	}
}

// listed remembers the entry info describes in a listing of view directory dir:
// a kernel that lists a directory names its entries by id afterwards.
func (l *locator) listed(info os.FileInfo, dir string) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		l.memo.put(st.Ino, dir, info.Name())
	}
}

// locate returns a remembered name of ino that the view still shows.
func (c *Caches) locate(_ *Base, ino uint64, shown func(p string) bool) (string, bool) {
	return c.locator.memo.find(ino, shown)
}
