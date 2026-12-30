package base

import (
	"bytes"
	"encoding/binary"
	"os"
	"slices"
	"sort"

	bolt "go.etcd.io/bbolt"
)

// rowSize is the bytes of a row, little-endian:
//
//	0  i64 seen, 0 for its record's   8  i64 ctime   16 u64 inode
//	24 i64 size   32 i64 mtime   40 u32 type   44 [16] sum
//
// A row a walk confirms or makes, having looked at every file of the
// directory, has its record's seen, which that walk extends. Any other row
// has a seen of its own that never changes: a file's older rows, and the
// newest row of a file that is gone or could not be read.
const rowSize = 44 + sumSize

func appendRow(buf []byte, e heldEntry, seen int64) []byte {
	le := binary.LittleEndian
	buf = le.AppendUint64(buf, uint64(seen))
	buf = le.AppendUint64(buf, uint64(e.ctime))
	buf = le.AppendUint64(buf, e.ino)
	buf = le.AppendUint64(buf, uint64(e.size))
	buf = le.AppendUint64(buf, uint64(e.mtime))
	buf = le.AppendUint32(buf, uint32(e.typ))
	return append(buf, e.sum[:]...)
}

// rowAt reads the row at the start of v, which holds one. A row with no seen
// of its own has dir, its record's.
func rowAt(v []byte, dir int64) (e heldEntry, seen int64) {
	le := binary.LittleEndian
	e.ctime = int64(le.Uint64(v[8:]))
	e.ino = le.Uint64(v[16:])
	e.size = int64(le.Uint64(v[24:]))
	e.mtime = int64(le.Uint64(v[32:]))
	e.typ = os.FileMode(le.Uint32(v[40:]))
	copy(e.sum[:], v[44:rowSize])
	if seen = int64(le.Uint64(v)); seen == 0 {
		seen = dir
	}
	return e, seen
}

// A ledgerRecord is a directory's value in the ledger: its id, from 1 on, and
// its files by name, each with its rows, newest first. Little-endian:
//
//	0 u64 id   8 u32 files   12 u32 offset of each file
//	and each file: u16 length of its name, the name, its rows
type ledgerRecord []byte

func (r ledgerRecord) id() uint64 {
	if len(r) < 12 {
		return 0
	}
	return binary.LittleEndian.Uint64(r)
}

func (r ledgerRecord) files() int {
	if len(r) < 12 {
		return 0
	}
	return int(binary.LittleEndian.Uint32(r[8:]))
}

// file returns the name and the rows of file i.
func (r ledgerRecord) file(i int) (name, rows []byte) {
	le, end := binary.LittleEndian, len(r)
	if i+1 < r.files() {
		end = int(le.Uint32(r[16+4*i:]))
	}
	f := r[le.Uint32(r[12+4*i:]):end]
	n := 2 + int(le.Uint16(f))
	return f[2:n], f[n:]
}

// find returns the rows of the file name.
func (r ledgerRecord) find(name string) []byte {
	n := r.files()
	i := sort.Search(n, func(i int) bool { got, _ := r.file(i); return string(got) >= name })
	if i < n {
		if got, rows := r.file(i); string(got) == name {
			return rows
		}
	}
	return nil
}

// The seens of seenChunk records with consecutive ids share a value, which a
// walk that finds them all as recorded writes once: a walk makes the records
// of a tree one after the other, and comes by them in that order again. A
// seen of 0 is none: the record was never walked whole. One of seenFloor is
// the ledger's floor, the start of the last walk that swept: a walk that
// finds a record as it is has nothing to write for it then, and the walks of
// a folder in which nothing changes write the floor alone (see
// [ledger.seenAt]). The value is the shorter of two forms, little-endian:
//
//	whole:  seenChunk times i64, the seen of each record
//	sparse: u8 the record's place in the chunk, i64 its seen, for each
//	        record that has one, in order
//
// Sparse is what is left of a chunk most of whose directories are gone.
const (
	seenChunk     = 128
	seenChunkSize = 8 * seenChunk
	seenSparse    = 9 // bytes of a record's seen in the sparse form
	seenFloor     = 1 // a record's seen: the ledger's floor
)

// seenKey is the key of the chunk with the seen of the record id, in buf:
// big-endian, so that the chunks stay in the order of their records.
func seenKey(buf []byte, id uint64) []byte {
	return binary.BigEndian.AppendUint64(buf[:0], id/seenChunk)
}

// seenIn reads the seen of the record id in the value of its chunk.
func seenIn(v []byte, id uint64) int64 {
	le, at := binary.LittleEndian, int(id%seenChunk)
	if len(v) == seenChunkSize {
		return int64(le.Uint64(v[8*at:]))
	}
	for ; len(v) >= seenSparse; v = v[seenSparse:] {
		if int(v[0]) == at {
			return int64(le.Uint64(v[1:]))
		}
	}
	return 0
}

// seensOf reads the value of a chunk.
func seensOf(v []byte) (seens [seenChunk]int64) {
	le := binary.LittleEndian
	if len(v) == seenChunkSize {
		for at := range seens {
			seens[at] = int64(le.Uint64(v[8*at:]))
		}
		return seens
	}
	for ; len(v) >= seenSparse; v = v[seenSparse:] {
		if at := int(v[0]); at < seenChunk {
			seens[at] = int64(le.Uint64(v[1:]))
		}
	}
	return seens
}

// appendSeens adds the value of a chunk to buf: nothing for one that holds no seen.
func appendSeens(buf []byte, seens *[seenChunk]int64) []byte {
	le, has := binary.LittleEndian, 0
	for _, seen := range seens {
		if seen != 0 {
			has++
		}
	}
	whole := has*seenSparse >= seenChunkSize
	for at, seen := range seens {
		if whole {
			buf = le.AppendUint64(buf, uint64(seen))
		} else if seen != 0 {
			buf = le.AppendUint64(append(buf, byte(at)), uint64(seen))
		}
	}
	return buf
}

// foundFile is a file of a directory as a walk found it. ok says that e
// describes its bytes: the ledger's newest row of the file is the file at its
// change time now, or the walk summed it, or it has none to sum. A file that
// could not be read as found is not ok: its rows end.
type foundFile struct {
	name string
	e    heldEntry
	ok   bool
}

// foundDir is the files a walk found in the directory at view path dir, by
// name; whole unless the walk stopped among them, having looked at files
// only. id is set instead when the directory is as its record of that id has
// it: the walk then has only the record's seen to write.
type foundDir struct {
	dir   string
	files []foundFile
	whole bool
	id    uint64
}

// look compares the files a walk found in directory dir, by name, with the
// directory's record, if it has one. It marks the files whose newest row is
// the file at its change time now, with that row's sum. It returns the
// record's id when the walk has only the record's seen to write: every file
// is such a one, by a row with the record's seen, and the record holds no
// other file and no older row.
func (l *ledger) look(dir string, files []foundFile) (id uint64, has bool) {
	l.db.View(func(tx *bolt.Tx) error {
		r := ledgerRecord(tx.Bucket(ledgerDirs).Get([]byte(dir)))
		n := r.files()
		same := n == len(files)
		has = r.id() != 0
		for i := range files {
			f := &files[i]
			var rows []byte
			if same {
				if name, at := r.file(i); string(name) == f.name {
					rows = at
				}
			}
			if rows == nil {
				same, rows = false, r.find(f.name)
			}
			if len(rows) >= rowSize {
				if e, _ := rowAt(rows, 0); e.same(f.e) && e.ctime == f.e.ctime {
					f.e.sum, f.ok = e.sum, true
					same = same && len(rows) == rowSize && binary.LittleEndian.Uint64(rows) == 0
					continue
				}
			}
			same = false
		}
		if same && n != 0 {
			id = r.id()
		}
		return nil
	})
	return id, has
}

// write records, in one transaction, the directories a walk begun at s
// found; live lists the fences of the live snapshots, whose rows it keeps.
// Only the folder's walker writes records.
func (l *ledger) write(found []foundDir, s int64, live []int64) error {
	if err := l.walking(s); err != nil {
		return err
	}
	w := &ledgerWriting{l: l, s: s, live: live}
	err := l.update(w, func() error {
		for _, d := range found {
			if err := w.record(d); err != nil {
				return err
			}
		}
		return nil
	})
	l.wrote(w, err)
	return err
}

// sweep ends the rows of the directories at or below roots that a walk begun
// at s, which came by every directory there is, did not come by: they are
// gone. A record no live fence uses a row of goes with them. The walk's
// start is the ledger's floor from then on: the records it passed need no
// seen written, and those it did not come by, of other roots, keep the floor
// there was as a seen of their own.
func (l *ledger) sweep(roots []string, s int64, live []int64) error {
	if err := l.walking(s); err != nil {
		return err
	}
	w := &ledgerWriting{l: l, s: s, live: live}
	err := l.update(w, func() error {
		var gone []string
		passed := func(dir, record []byte) {
			if record != nil && w.seenOf(ledgerRecord(record).id()) < s {
				gone = append(gone, string(dir))
			}
		}
		c := w.dirs.Cursor()
		for _, root := range roots {
			passed([]byte(root), w.dirs.Get([]byte(root)))
			below := []byte(root + "/")
			for dir, record := c.Seek(below); bytes.HasPrefix(dir, below); dir, record = c.Next() {
				passed(dir, record)
			}
		}
		for _, dir := range gone {
			if err := w.record(foundDir{dir: dir, whole: true}); err != nil {
				return err
			}
		}
		if s > l.floor {
			if err := w.level(false, l.floor); err != nil {
				return err
			}
			return w.floor(s)
		}
		return nil
	})
	if err != nil {
		l.wrote(w, err)
		return err
	}
	l.swept(s)
	return nil
}

// ledgerWriting is a transaction that writes records for a walk begun at s.
// It holds one chunk of seens, the one read or changed last, and writes it
// when it comes to another and at its end (flush): a walk comes by the
// records of a chunk one after the other.
type ledgerWriting struct {
	l                 *ledger
	dirs, seens, meta *bolt.Bucket
	s                 int64
	live              []int64
	key               []byte   // a chunk's key
	offs              []uint32 // the record being made: where each file begins in files
	files             []byte

	chunk   [seenChunk]int64
	at      uint64 // chunk is that of the records from at*seenChunk on, if held
	held    bool
	changed bool     // chunk is not what the bucket has
	err     error    // the first from writing a chunk, which flush returns
	passing []uint64 // the records found as they are, for the ledger to note once this commits
	wrote   bool     // the transaction changes what the store has
}

// begin has w write in tx.
func (w *ledgerWriting) begin(tx *bolt.Tx) {
	w.dirs, w.seens, w.meta, w.key = tx.Bucket(ledgerDirs), tx.Bucket(ledgerSeens), tx.Bucket(ledgerMeta), make([]byte, 8)
	// A walk makes records by path, and their ids, in order: fill the pages it splits.
	w.dirs.FillPercent, w.seens.FillPercent = 0.9, 1
}

// seen returns the place of the seen of record id, in the chunk held.
func (w *ledgerWriting) seen(id uint64) *int64 {
	if !w.held || w.at != id/seenChunk {
		w.flush()
		w.at, w.held = id/seenChunk, true
		w.chunk = seensOf(w.seens.Get(seenKey(w.key, id)))
	}
	return &w.chunk[id%seenChunk]
}

// flush writes the chunk held, if it changed, and returns the first error
// of any such write.
func (w *ledgerWriting) flush() error {
	if !w.changed {
		return w.err
	}
	w.changed, w.wrote = false, true
	w.key = seenKey(w.key, w.at*seenChunk)
	var err error
	// The value is the bucket's until the commit: one of its own each time.
	if value := appendSeens(nil, &w.chunk); len(value) == 0 {
		err = w.seens.Delete(w.key)
	} else {
		err = w.seens.Put(w.key, value)
	}
	if w.err == nil {
		w.err = err
	}
	return w.err
}

// floor writes the ledger's floor.
func (w *ledgerWriting) floor(s int64) error {
	w.wrote = true
	return w.meta.Put(ledgerFloor, binary.LittleEndian.AppendUint64(nil, uint64(s)))
}

// seenOf returns the seen of record id.
func (w *ledgerWriting) seenOf(id uint64) int64 { return w.l.seenAt(*w.seen(id), id) }

// saw extends the seen of record id to the walk's start: its seen is the
// floor's from now on, and the walk passed it. A seen at or past the walk's
// start, the clock set back, stays. The record takes the walk's start as a
// seen of its own where the floor would vouch for less or for more: its
// seen, or with own that of a row which takes the record's from now on, is
// past the floor, which a daemon killed before the sweep would be left
// with; or the walk began before the floor, the clock set back as well.
func (w *ledgerWriting) saw(id uint64, own bool) {
	seen := w.seen(id)
	if *seen != seenFloor && *seen >= w.s {
		return
	}
	if own || *seen != seenFloor && (*seen > w.l.floor || w.s <= w.l.floor) {
		*seen, w.changed = w.s, true
		return
	}
	if *seen != seenFloor {
		*seen, w.changed = seenFloor, true
	}
	w.passing = append(w.passing, id)
}

// level gives every record whose seen is the floor's, and that the walk in
// hand passed or did not pass before this transaction, the seen to of its
// own: what it has before the floor moves or the passes are forgotten.
func (w *ledgerWriting) level(passed bool, to int64) error {
	if err := w.flush(); err != nil {
		return err
	}
	w.held = false
	// A bucket is not written while it is read through.
	var keys, values [][]byte
	err := w.seens.ForEach(func(key, value []byte) error {
		if len(key) != 8 {
			return nil
		}
		first := binary.BigEndian.Uint64(key) * seenChunk
		seens, changed := seensOf(value), false
		for at := range seens {
			if seens[at] == seenFloor && w.l.passed(first+uint64(at)) == passed {
				seens[at], changed = to, true
			}
		}
		if changed {
			keys, values = append(keys, bytes.Clone(key)), append(values, appendSeens(nil, &seens))
		}
		return nil
	})
	for i, key := range keys {
		if err != nil {
			break
		}
		if w.wrote = true; len(values[i]) == 0 {
			err = w.seens.Delete(key)
		} else {
			err = w.seens.Put(key, values[i])
		}
	}
	return err
}

// forget ends the seen of record id, which is gone.
func (w *ledgerWriting) forget(id uint64) {
	if seen := w.seen(id); *seen != 0 {
		*seen, w.changed = 0, true
	}
}

// addFile begins a file of the record being made; its rows follow in w.files.
func addFile[S string | []byte](w *ledgerWriting, name S) {
	w.offs = append(w.offs, uint32(len(w.files)))
	w.files = append(binary.LittleEndian.AppendUint16(w.files, uint16(len(name))), name...)
}

// keep adds the rows a live fence uses, each with a seen of its own: was for
// a row that had its record's.
func (w *ledgerWriting) keep(rows []byte, was int64) {
	for ; len(rows) >= rowSize; rows = rows[rowSize:] {
		e, seen := rowAt(rows, was)
		if slices.ContainsFunc(w.live, func(f int64) bool { return fenced(f, e.ctime, seen) }) {
			w.files = appendRow(w.files, e, seen)
		}
	}
}

// endFile ends the file begun last, which is none of the record's unless it has a row.
func (w *ledgerWriting) endFile() {
	at := int(w.offs[len(w.offs)-1])
	if at+2+int(binary.LittleEndian.Uint16(w.files[at:])) == len(w.files) {
		w.offs, w.files = w.offs[:len(w.offs)-1], w.files[:at]
	}
}

// record writes what the walk found in a directory: the seen of its record,
// or the record made anew from the one there is and the files found. A file
// keeps its newest row when that is the file at its change time now, and
// otherwise gets a new one for a file that is ok; of its other rows it keeps
// those a live fence uses. The same goes for the rows of a file the walk did
// not find, unless it stopped before it looked at every file: it then leaves
// those as they are. A record left without a file is removed.
func (w *ledgerWriting) record(d foundDir) error {
	if d.id != 0 {
		w.saw(d.id, false)
		return nil
	}
	le, path := binary.LittleEndian, []byte(d.dir)
	old := ledgerRecord(w.dirs.Get(path))
	id, was := old.id(), int64(0)
	if id != 0 {
		was = w.seenOf(id)
	}
	// The rows of the files found take the record's seen, the walk's start
	// from now on, unless the walk stopped early or the clock was set back.
	extend, past := d.whole && w.s >= was, false
	w.offs, w.files = w.offs[:0], w.files[:0]
	i, n := 0, old.files()
	// pass adds the record's files before the file name, or all that are
	// left, which the walk did not find, and returns the rows of that file.
	pass := func(name string, rest bool) []byte {
		for ; i < n; i++ {
			got, rows := old.file(i)
			if !rest && string(got) >= name {
				if string(got) != name {
					return nil
				}
				i++
				return rows
			}
			addFile(w, got)
			if d.whole {
				w.keep(rows, was)
			} else {
				w.files = append(w.files, rows...)
			}
			w.endFile()
		}
		return nil
	}
	for _, f := range d.files {
		rows := pass(f.name, false)
		addFile(w, f.name)
		if f.ok {
			e, seen, own := f.e, w.s, int64(0)
			if len(rows) >= rowSize {
				if newest, _ := rowAt(rows, 0); newest.same(f.e) && newest.ctime == f.e.ctime {
					own = int64(le.Uint64(rows)) // 0: the row has its record's seen
					if e, rows = newest, rows[rowSize:]; own == 0 && !extend {
						seen = 0 // and keeps it: the record's stays
					} else {
						seen = max(seen, own)
					}
				}
			}
			if extend && seen == w.s {
				seen = 0
			}
			past = past || seen == 0 && own > w.l.floor
			w.files = appendRow(w.files, e, seen)
		}
		w.keep(rows, was)
		w.endFile()
	}
	pass("", true)
	if len(w.offs) == 0 {
		if id == 0 {
			return nil
		}
		w.wrote = true
		if err := w.dirs.Delete(path); err != nil {
			return err
		}
		w.forget(id)
		return nil
	}
	if id == 0 {
		next, err := w.dirs.NextSequence()
		if err != nil {
			return err
		}
		id = next
	}
	head := 12 + 4*len(w.offs)
	value := make([]byte, head, head+len(w.files))
	le.PutUint64(value, id)
	le.PutUint32(value[8:], uint32(len(w.offs)))
	for i, at := range w.offs {
		le.PutUint32(value[12+4*i:], uint32(head)+at)
	}
	if value = append(value, w.files...); !bytes.Equal(value, old) {
		w.wrote = true
		if err := w.dirs.Put(path, value); err != nil {
			return err
		}
	}
	// Only a row has the record's seen: that of a directory with no file
	// left, whose rows all have their own, stays, and no later walk writes it.
	if extend && len(d.files) != 0 {
		w.saw(id, past)
	}
	return nil
}
