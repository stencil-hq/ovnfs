package base

import (
	"os"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// ledgerKilled opens a ledger on a copy of what l's store holds now: what a
// daemon finds that starts after this one was killed here.
func ledgerKilled(t *testing.T, l *ledger) *ledger {
	t.Helper()
	data, err := os.ReadFile(l.file)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file, _ := ledgerFile(dir, l.folder)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return openTestLedger(t, dir, l.folder)
}

// ledgerValues returns all the ledger's store holds, by bucket and key.
func ledgerValues(t *testing.T, l *ledger) map[string]string {
	t.Helper()
	values := map[string]string{}
	err := l.db.View(func(tx *bolt.Tx) error {
		return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
			return b.ForEach(func(key, value []byte) error {
				values[string(name)+"/"+string(key)] = string(value)
				return nil
			})
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return values
}

// ledgerWrites counts the writes that changed what the ledger's store holds.
func ledgerWrites(l *ledger) uint64 { return l.writes }

// ledgerHolds counts what the ledger holds, for checkHolds: the directories
// it has rows of, their rows, and the fences of live snapshots.
func ledgerHolds(l *ledger) (records, rows, fences int, err error) {
	err = l.db.View(func(tx *bolt.Tx) error {
		fences = tx.Bucket(ledgerFences).Stats().KeyN
		return tx.Bucket(ledgerDirs).ForEach(func(_, v []byte) error {
			records++
			for r, i := ledgerRecord(v), 0; i < r.files(); i++ {
				_, of := r.file(i)
				rows += len(of) / rowSize
			}
			return nil
		})
	})
	return records, rows, fences, err
}
