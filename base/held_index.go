package base

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"

	"github.com/stencil-hq/ovnfs/internal/mapped"
)

// heldIndex locates lines of heldFile without keeping the paths or entries
// on the heap. Each run is an open-addressed table of (hash, line length,
// byte offset). Seal a full run on disk before starting the next, so even
// a walk of millions of files needs at most one 4 MiB table under construction.
// The tables are disposable: held itself remains the same JSON lines, in any
// order, including on an older daemon.
const (
	heldSlots    = 1 << 18
	heldSlotSize = 16
)

type heldIndex struct {
	runs  []*mapped.File
	temps []string // files that cannot be removed until unmapped (Windows)
	table []byte
	used  int
}

// add indexes a line of a walk in progress, or of a reopened snapshot on
// first use. Low bits select the slot; the full path must still match.
func (x *heldIndex) add(dir string, hash uint32, off int64, length int) error {
	if x.used == heldSlots*3/4 {
		if err := x.seal(dir); err != nil {
			return err
		}
	}
	if x.used*4 >= len(x.table)/heldSlotSize*3 {
		old := x.table
		x.table = make([]byte, max(64*heldSlotSize, 2*len(old)))
		for len(old) != 0 {
			if binary.LittleEndian.Uint32(old[4:]) != 0 {
				copy(x.empty(binary.LittleEndian.Uint32(old)), old[:heldSlotSize])
			}
			old = old[heldSlotSize:]
		}
	}
	slot := x.empty(hash)
	binary.LittleEndian.PutUint32(slot, hash)
	binary.LittleEndian.PutUint32(slot[4:], uint32(length))
	binary.LittleEndian.PutUint64(slot[8:], uint64(off))
	x.used++
	return nil
}

func (x *heldIndex) empty(hash uint32) []byte {
	mask := uint32(len(x.table)/heldSlotSize - 1)
	for i := hash & mask; ; i = (i + 1) & mask {
		slot := x.table[i*heldSlotSize:]
		if binary.LittleEndian.Uint32(slot[4:]) == 0 {
			return slot
		}
	}
}

// seal spills the table to a private, read-only mapping. Small tables cost
// at most a page and need no file. Close releases a mapping under the same
// lock as readers, including another snapshot's walk reusing our sums.
func (x *heldIndex) seal(dir string) error {
	if x.used == 0 {
		return nil
	}
	var m *mapped.File
	if len(x.table) <= 4096 {
		m = mapped.Bytes(x.table)
	} else {
		f, err := os.CreateTemp(dir, "held-index-*")
		if err != nil {
			return err
		}
		_, err = f.Write(x.table)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			m, err = mapped.Open(f.Name())
		}
		if os.Remove(f.Name()) != nil {
			x.temps = append(x.temps, f.Name())
		}
		if err != nil {
			return err
		}
	}
	x.runs = append(x.runs, m)
	x.table, x.used = nil, 0
	return nil
}

func (x *heldIndex) close() {
	for _, m := range x.runs {
		m.Close()
	}
	for _, name := range x.temps {
		os.Remove(name)
	}
	*x = heldIndex{}
}

func (x *heldIndex) load(dir string, data io.Reader) error {
	err := scanHeld(data, func(h uint32, off int64, line []byte) error {
		return x.add(dir, h, off, len(line))
	})
	if err != nil {
		return err
	}
	return x.seal(dir)
}

// scanHeld keeps the exact byte offsets, including any trailing CR.
func scanHeld(data io.Reader, visit func(uint32, int64, []byte) error) error {
	s := bufio.NewScanner(data)
	s.Buffer(make([]byte, 64<<10), 1<<20)
	s.Split(func(b []byte, eof bool) (int, []byte, error) {
		if n := bytes.IndexByte(b, '\n'); n >= 0 {
			return n + 1, b[:n], nil
		}
		if eof && len(b) > 0 {
			return len(b), b, nil
		}
		return 0, nil, nil
	})
	var off int64
	for s.Scan() {
		line := s.Bytes()
		if h, ok := heldHash(line); ok {
			if err := visit(h, off, line); err != nil {
				return err
			}
		}
		off += int64(len(line)) + 1
	}
	return s.Err()
}

// heldHash skips the rest of an ordinary heldReport. Escaped paths and
// records with different field order go through the JSON decoder.
func heldHash(line []byte) (uint32, bool) {
	const prefix = `{"p":"`
	if bytes.HasPrefix(line, []byte(prefix)) {
		p := line[len(prefix):]
		if n := bytes.IndexByte(p, '"'); n >= 0 && bytes.IndexByte(p[:n], '\\') < 0 {
			return uint32(pathHash(p[:n])), true
		}
	}
	var r heldReport
	if json.Unmarshal(line, &r) != nil || r.Path == "" {
		return 0, false
	}
	return uint32(pathHash(r.Path)), true
}

func (x *heldIndex) find(r *heldRecord, p string) (heldEntry, bool) {
	h := uint32(pathHash(p))
	if x.used != 0 {
		if e, ok := r.probe(mapped.Bytes(x.table), h, p); ok {
			return e, true
		}
	}
	for i := len(x.runs) - 1; i >= 0; i-- {
		if e, ok := r.probe(x.runs[i], h, p); ok {
			return e, true
		}
	}
	return heldEntry{}, false
}

func (r *heldRecord) probe(table *mapped.File, hash uint32, p string) (heldEntry, bool) {
	mask := uint32(table.Size()/heldSlotSize - 1)
	for i := hash & mask; ; i = (i + 1) & mask {
		slot, err := table.Slice(int64(i)*heldSlotSize, heldSlotSize)
		if err != nil {
			break
		}
		length := binary.LittleEndian.Uint32(slot[4:])
		if length == 0 {
			break
		}
		if binary.LittleEndian.Uint32(slot) == hash {
			off := int64(binary.LittleEndian.Uint64(slot[8:]))
			if e, ok := r.read(off, int64(length), p); ok {
				return e, true
			}
		}
	}
	return heldEntry{}, false
}
