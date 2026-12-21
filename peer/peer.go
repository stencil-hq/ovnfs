// Package peer is the link protocol that attaches a checkout on one machine to
// another: the source machine offers a snapshot (every leaf with its git id),
// the remote machine accepts it and then fetches blob content lazily, verifying
// each blob by its id before it enters the remote's store.
//
// A link is a single full-duplex byte stream (typically ssh stdio), so
// everything travels as frames:
//
//	[type u8][length u32 big-endian][payload]
//
// The header layout never changes between protocol versions, so a mismatch is
// always reported rather than misparsed. Frames, by direction:
//
//	source→remote 'O' offer:   "OVNL" version(u32) gzip(JSON Offer); first frame, ≤64 MiB
//	remote→source 'A' answer:  "OVNL" version(u32) JSON {accepted|error}; first frame
//	remote→source 'R' request: repeated tag(u32) id len(uvarint) path
//	source→remote 'B' begin:   tag(u32) size(u64) first chunk
//	source→remote 'D' data:    tag(u32) chunk (≤256 KiB)
//	source→remote 'X' error:   tag(u32) message; the blob is abandoned
//	either        'Q' goodbye: empty; the sender closes cleanly after it
//
// An offer of SHA-1 content alone uses version 5, whose ids are 20 raw bytes.
// Version 6 also carries 32-byte SHA-256 ids: each request and search id is
// prefixed with its length (u8), and a pull's base tree id or blob header
// takes its id length from the frame size. Neither side frames an id its
// version cannot carry. The answer, a refusal included, uses the offer's
// version whenever this side speaks it, so that the source can read it.
//
// Source-initiated pulls use 'P' (tag and base tree id) and 'K' (cancel tag).
// The remote replies with tagged 'M' metadata chunks, 'N' metadata end,
// 'J' blob headers (raw id and u64 size), 'L' blob chunks and 'E' completion,
// or 'F' with an error message. Metadata is JSON Pulled without Data; blobs
// travel as raw bytes, each chunk at most 256 KiB. Pulls and fetches interleave.
//
// Source-initiated pushes use 'U' (tag): the remote then fetches, with ordinary
// requests in batches, every blob its checkouts attached from the source still
// lack. It reports 'Y' progress (tag, then blobs, bytes, total blobs and total
// bytes as u64) once before fetching and then at most every 250 ms, and ends
// with 'V' (the same fields, final) or 'G' (tag and an error message). 'K'
// cancels a push as it does a pull; pull and push tags share one sequence.
//
// Tags are chosen by the remote, one per requested blob. The source streams up
// to four blobs at once, interleaving their chunks; a blob is complete once
// its announced size has arrived. Every frame other than the offer is capped
// at 1 MiB.
//
// Remote searches scan blobs where their bytes are, moving only results:
//
//	remote→source 'S' search: tag(u32) len(uvarint) JSON grep.Query, then repeated id len(uvarint) path
//	remote→source 'C' cancel: tag(u32); the source stops and sends nothing more for it
//	source→remote 'H' hits:   tag(u32) chunk (≤256 KiB) of JSON []grep.Outcome, one per id in request order
//	source→remote 'Z' done:   tag(u32) [error message]; without a message the hits are complete
//
// Search tags are chosen by the remote, one per request frame, independent of
// blob tags. The source scans up to four requests at once; a blob it cannot
// produce comes back unsearched; nothing a search reads enters the remote's store.
package peer

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"time"

	"github.com/stencil-hq/ovnfs/api"
	"github.com/stencil-hq/ovnfs/git"
	"github.com/stencil-hq/ovnfs/manifest"
	"github.com/stencil-hq/ovnfs/rules"
	"github.com/stencil-hq/ovnfs/store"
)

// Version adds a one-byte raw ID length to request and search entries.
// SHA-1-only offers retain the original version 5 framing.
const Version = 6
const legacyVersion = 5

// Entry is one leaf of an offered snapshot (blob, symlink, or empty dir as store.ModeDir/store.EmptyTree).
type Entry struct {
	Path  string    `json:"p"`
	Mode  uint32    `json:"m"`
	ID    store.OID `json:"o"`
	Size  int64     `json:"s"`
	Mtime int64     `json:"t"` // unix nanoseconds
}

// Offer is what the source machine sends first: everything the remote needs to show the snapshot before any content moves.
type Offer struct {
	Node    string                 `json:"node"`   // sending daemon's stable id
	Source  string                 `json:"source"` // display, e.g. "laptop:/src/app"
	Name    string                 `json:"name"`   // checkout name wanted on the remote ("" = derive)
	Tree    store.OID              `json:"tree"`
	Lock    manifest.Lock          `json:"lock"`
	Files   []Entry                `json:"files"` // sorted by path
	Roots   map[string]rules.Class `json:"roots"`
	Created time.Time              `json:"created"`
	// Origins are commits on the source's git upstreams. A remote that can
	// fetch them reads committed content from there and asks this link only
	// for the rest; older remotes ignore them.
	Origins []git.Origin `json:"origins,omitempty"`
	// Formats maps each repository root of the offered snapshot to its store
	// format; a SHA-256 root is what makes the offer need link protocol version 6.
	Formats map[string]store.Format `json:"formats,omitempty"`
}

// Pulled contains a remote snapshot's source changes since the offered tree.
// Base and Files contain only changed paths; a missing entry means absence.
// Data contains every non-directory blob referenced by either map.
type Pulled struct {
	Snapshot api.Snapshot          `json:"snapshot"`
	Base     map[string]store.File `json:"base"`
	Files    map[string]store.File `json:"files"`
	Data     map[store.OID][]byte  `json:"data"`
}

// Pushed is how far a push got: the blobs fetched so far and their offered
// sizes, out of those the remote lacked when it started.
type Pushed struct {
	Blobs, Bytes           int64
	TotalBlobs, TotalBytes int64
}

// appendPushed encodes p as the four u64 of a progress or completion frame.
func appendPushed(b []byte, p Pushed) []byte {
	for _, n := range []int64{p.Blobs, p.Bytes, p.TotalBlobs, p.TotalBytes} {
		b = binary.BigEndian.AppendUint64(b, uint64(n))
	}
	return b
}

// decodePushed reads the four u64 of a progress or completion frame.
func decodePushed(body []byte) (Pushed, error) {
	if len(body) != 32 {
		return Pushed{}, errors.New("protocol error: invalid push progress")
	}
	var n [4]int64
	for i := range n {
		v := binary.BigEndian.Uint64(body[8*i:])
		if v > math.MaxInt64 {
			return Pushed{}, errors.New("protocol error: push progress out of range")
		}
		n[i] = int64(v)
	}
	return Pushed{Blobs: n[0], Bytes: n[1], TotalBlobs: n[2], TotalBytes: n[3]}, nil
}

// Accepted is the remote side's answer to an offer.
type Accepted struct {
	Checkout string `json:"checkout"`
	Path     string `json:"path"` // where the checkout appears on the remote machine
	Host     string `json:"host"`
}

// Frame types; see the package comment for their payloads.
const (
	frameOffer   byte = 'O'
	frameAnswer  byte = 'A'
	frameRequest byte = 'R'
	frameBegin   byte = 'B'
	frameData    byte = 'D'
	frameError   byte = 'X'
	frameBye     byte = 'Q'
	framePull    byte = 'P' // tag and base tree id
	framePush    byte = 'U' // tag
	frameCancel  byte = 'K' // pull or push tag
	frameMeta    byte = 'M' // tag and metadata chunk
	frameMetaEnd byte = 'N' // tag, ends metadata
	frameBlob    byte = 'J' // tag, blob id, size
	frameChunk   byte = 'L' // tag and blob chunk
	framePulled  byte = 'E' // tag, completes pull
	framePullErr byte = 'F' // tag and error message
	framePushing byte = 'Y' // tag and push progress
	framePushed  byte = 'V' // tag and final push progress; completes push
	framePushErr byte = 'G' // tag and error message
	frameSearch  byte = 'S' // tag, query and wanted blobs
	frameAbort   byte = 'C' // search tag
	frameHits    byte = 'H' // tag and results chunk
	frameFound   byte = 'Z' // tag, ends results, optional error message
)

// Wire limits.
const (
	headerSize   = 5        // frame type and length
	maxOffer     = 64 << 20 // compressed offer frame
	maxOfferJSON = 1 << 30  // offer after decompression
	maxFrame     = 1 << 20  // any frame but the offer
	chunkSize    = 256 << 10
	requestBatch = 512 << 10 // request frames are split near this size
	maxPathHint  = 64 << 10  // longest path hint a request may carry
	maxMessage   = 4 << 10   // longest error message sent over the link
	maxQuery     = 256 << 10 // longest search query JSON
	maxResults   = 1 << 30   // longest results JSON of one search request
	streams      = 4         // blobs the source streams at once
	searchers    = 4         // search requests the source scans at once
	byeTimeout   = time.Second
)

// magic opens both handshake payloads so a stream that is not a link (say, a shell banner) is named as such.
var magic = []byte("OVNL")

// errBye marks a read loop that ended because the other side said goodbye.
var errBye = errors.New("goodbye")

// errClosed is what waiters see when the link ended cleanly under them.
var errClosed = errors.New("link closed")

// frame builds one frame of typ whose payload is the concatenation of parts.
func frame(typ byte, parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	b := make([]byte, headerSize, headerSize+n)
	for _, p := range parts {
		b = append(b, p...)
	}
	seal(b, typ)
	return b
}

// seal fills in the header of b, a complete frame whose first headerSize bytes are reserved.
func seal(b []byte, typ byte) {
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:headerSize], uint32(len(b)-headerSize))
}

// frameReader reads frames from a stream, reusing one buffer for ordinary frames.
type frameReader struct {
	r   *bufio.Reader
	buf []byte
}

// newFrameReader reads frames from r.
func newFrameReader(r io.Reader) *frameReader {
	return &frameReader{r: bufio.NewReaderSize(r, 64<<10)}
}

// next reads one frame. The payload is valid until the next call. If want is
// nonzero, any other frame type is rejected before its payload is read. A
// stream ending between frames returns io.EOF, inside one io.ErrUnexpectedEOF.
func (fr *frameReader) next(want byte) (byte, []byte, error) {
	var h [headerSize]byte
	if _, err := io.ReadFull(fr.r, h[:]); err != nil {
		return 0, nil, err
	}
	typ, n := h[0], binary.BigEndian.Uint32(h[1:])
	if want != 0 && typ != want {
		return 0, nil, fmt.Errorf("not an ovnfs link stream: got frame %q, want %q", typ, want)
	}
	limit := uint32(maxFrame)
	if typ == frameOffer {
		limit = maxOffer
	}
	if n > limit {
		return 0, nil, fmt.Errorf("frame %q of %d bytes exceeds the %d-byte limit", typ, n, limit)
	}
	var p []byte
	if n > maxFrame {
		p = make([]byte, n) // a large offer is read once; do not keep its buffer
	} else {
		if cap(fr.buf) < int(n) {
			fr.buf = make([]byte, maxFrame)
		}
		p = fr.buf[:n]
	}
	if _, err := io.ReadFull(fr.r, p); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return typ, p, nil
}

// hello is the version header that opens both handshake payloads.
func hello(version uint32) []byte {
	return binary.BigEndian.AppendUint32(append([]byte(nil), magic...), version)
}

// version is the link protocol version the offer needs: Version once its tree,
// a repository or a file is SHA-256, else legacyVersion.
func (o Offer) version() uint32 {
	if o.Tree.Format() == store.SHA256 {
		return Version
	}
	for _, format := range o.Formats {
		if format == store.SHA256 {
			return Version
		}
	}
	for _, e := range o.Files {
		if e.ID.Format() == store.SHA256 {
			return Version
		}
	}
	return legacyVersion
}

// checkHello strips the version header from a handshake payload sent by who,
// returning its version and the rest. It fails, with version 0, on a foreign
// stream or a version this side does not speak.
func checkHello(p []byte, who string) (uint32, []byte, error) {
	if len(p) < len(magic)+4 || !bytes.Equal(p[:len(magic)], magic) {
		return 0, nil, errors.New("not an ovnfs link stream: missing protocol header")
	}
	v := binary.BigEndian.Uint32(p[len(magic):])
	if v != Version && v != legacyVersion {
		return 0, nil, fmt.Errorf("%s speaks link protocol version %d, this side speaks version %d", who, v, Version)
	}
	return v, p[len(magic)+4:], nil
}

// answer is the remote's first frame: exactly one of its fields is set.
type answer struct {
	Accepted *Accepted `json:"accepted,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// encodeOffer compresses an offer into a handshake payload of version.
func encodeOffer(o Offer, version uint32) ([]byte, error) {
	var buf bytes.Buffer
	buf.Write(hello(version))
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(o); err != nil {
		return nil, fmt.Errorf("encode offer: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("encode offer: %w", err)
	}
	if buf.Len() > maxOffer {
		return nil, fmt.Errorf("encode offer: %d compressed bytes exceed the %d-byte limit", buf.Len(), maxOffer)
	}
	return buf.Bytes(), nil
}

// decodeOffer decompresses and checks an offer body (the payload after the version header).
func decodeOffer(body []byte) (Offer, error) {
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return Offer{}, fmt.Errorf("decode offer: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(zr, maxOfferJSON+1))
	if err != nil {
		return Offer{}, fmt.Errorf("decode offer: %w", err)
	}
	if len(data) > maxOfferJSON {
		return Offer{}, fmt.Errorf("decode offer: more than %d bytes uncompressed", maxOfferJSON)
	}
	var o Offer
	if err := json.Unmarshal(data, &o); err != nil {
		return Offer{}, fmt.Errorf("decode offer: %w", err)
	}
	if err := o.check(); err != nil {
		return Offer{}, fmt.Errorf("decode offer: %w", err)
	}
	return o, nil
}

// check rejects an offer the remote could not show safely: malformed ids, unknown modes, or paths escaping the checkout.
func (o *Offer) check() error {
	if !o.Tree.Valid() {
		return fmt.Errorf("malformed tree id %q", o.Tree)
	}
	for _, e := range o.Files {
		if !fs.ValidPath(e.Path) || e.Path == "." {
			return fmt.Errorf("invalid path %q", e.Path)
		}
		switch e.Mode {
		case store.ModeFile, store.ModeExec, store.ModeSymlink:
			if !e.ID.Valid() {
				return fmt.Errorf("%s: malformed id %q", e.Path, e.ID)
			}
			if e.Size < 0 {
				return fmt.Errorf("%s: negative size %d", e.Path, e.Size)
			}
		case store.ModeDir:
			if !e.ID.IsEmptyTree() {
				return fmt.Errorf("%s: directory leaf is not the empty tree", e.Path)
			}
		default:
			return fmt.Errorf("%s: unknown mode %o", e.Path, e.Mode)
		}
	}
	for root, format := range o.Formats {
		if root == "" || format != store.SHA1 && format != store.SHA256 {
			return fmt.Errorf("invalid repository format at %q", root)
		}
	}
	for _, origin := range o.Origins {
		if err := origin.Valid(); err != nil {
			return err
		}
	}
	return nil
}

// clip bounds an error message sent over the link.
func clip(msg string) []byte {
	if len(msg) > maxMessage {
		msg = msg[:maxMessage]
	}
	return []byte(msg)
}

// request is one wanted blob on the wire.
type request struct {
	tag  uint32
	id   store.OID
	path string
}

// encodeRequests packs requests into as many request frames as their size needs.
func encodeRequests(reqs []request, wide bool) [][]byte {
	var frames [][]byte
	b := make([]byte, headerSize, 4096)
	for _, r := range reqs {
		b = binary.BigEndian.AppendUint32(b, r.tag)
		b = appendID(b, r.id, wide)
		b = binary.AppendUvarint(b, uint64(len(r.path)))
		b = append(b, r.path...)
		if len(b) >= requestBatch {
			seal(b, frameRequest)
			frames = append(frames, b)
			b = make([]byte, headerSize, 4096)
		}
	}
	if len(b) > headerSize {
		seal(b, frameRequest)
		frames = append(frames, b)
	}
	return frames
}

// decodeRequests unpacks a request frame's payload.
func decodeRequests(p []byte, wide bool) ([]request, error) {
	var reqs []request
	for len(p) > 0 {
		if len(p) < 4 {
			return nil, errors.New("truncated request")
		}
		r := request{tag: binary.BigEndian.Uint32(p)}
		r.id, p = readID(p[4:], wide)
		if r.id == "" {
			return nil, errors.New("invalid request id")
		}
		n, k := binary.Uvarint(p)
		if k <= 0 || n > uint64(len(p)-k) {
			return nil, errors.New("truncated request path")
		}
		r.path = string(p[k : k+int(n)])
		p = p[k+int(n):]
		reqs = append(reqs, r)
	}
	return reqs, nil
}

// carries reports whether framing of the given width holds id: narrow
// (version 5) framing has room for 20-byte SHA-1 ids only.
func carries(wide bool, id store.OID) bool { return wide || id.Format() == store.SHA1 }

func appendID(dst []byte, id store.OID, wide bool) []byte {
	if wide {
		dst = append(dst, byte(len(id)/2))
	}
	for i := 0; i < len(id); i += 2 {
		dst = append(dst, unhex(id[i])<<4|unhex(id[i+1]))
	}
	return dst
}

func readID(p []byte, wide bool) (store.OID, []byte) {
	size := 20
	if wide && len(p) > 0 {
		size, p = int(p[0]), p[1:]
	}
	if size != 20 && size != 32 || len(p) < size {
		return "", nil
	}
	return store.OID(fmt.Sprintf("%x", p[:size])), p[size:]
}

func hexID(id store.OID) ([]byte, bool) {
	if !id.Valid() {
		return nil, false
	}
	return appendID(make([]byte, 0, len(id)/2), id, false), true
}

// unhex is the value of one lowercase hex digit.
func unhex(c byte) byte {
	if c <= '9' {
		return c - '0'
	}
	return c - 'a' + 10
}
