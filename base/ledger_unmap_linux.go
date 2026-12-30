package base

import (
	"syscall"

	bolt "go.etcd.io/bbolt"
)

// unmap lets go of the pages of the database that reads brought into its
// mapping, which a walk does with every record. They stay in the page cache,
// where a later read finds them, and no longer count as the daemon's memory.
func (l *ledger) unmap() {
	l.db.View(func(tx *bolt.Tx) error {
		// The mapping stays where it is while a transaction reads from it.
		syscall.Syscall(syscall.SYS_MADVISE, l.db.Info().Data, uintptr(tx.Size()), syscall.MADV_DONTNEED)
		return nil
	})
}
