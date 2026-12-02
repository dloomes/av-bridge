package maps

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"golang.org/x/sync/singleflight"
)

// A minimal PMTiles v3 reader (https://github.com/protomaps/PMTiles/blob/main/spec/v3/spec.md):
// the fixed 127-byte header, varint-encoded directories (root + leaves),
// FindTile and a ranged read of the tile bytes. Just what serving one
// archive needs; no writing, no metadata.
//
// The archive is untrusted input as far as this code goes: every offset and
// length is bounds-checked (without overflowing) against the section it
// belongs to and the object's size before it is used, and every read and
// decompression is size-capped, so a corrupt or hostile file yields
// errCorrupt, never a panic or a huge allocation.

const (
	headerLen = 127
	// rootFetchLen is how much of the archive start is read to get the
	// header and the root directory; the spec keeps both in the first 16 KiB.
	rootFetchLen = 16384

	maxTileLen     = 4 << 20  // largest tile served
	maxLeafLen     = 16 << 20 // largest (compressed) leaf directory read
	maxDirDecoded  = 16 << 20 // largest decompressed directory
	minEntryVarint = 4        // bytes per directory entry, at least one per field
)

// errCorrupt marks an archive that breaks the format's rules.
var errCorrupt = errors.New("pmtiles: corrupt archive")

func corrupt(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errCorrupt}, a...)...)
}

// Compression codes.
const (
	compUnknown = 0
	compNone    = 1
	compGzip    = 2
	compBrotli  = 3
	compZstd    = 4
)

// tileTypeMVT is the Mapbox Vector Tile type code.
const tileTypeMVT = 1

type pmHeader struct {
	RootOffset, RootLength         uint64
	MetadataOffset, MetadataLength uint64
	LeafDirOffset, LeafDirLength   uint64
	TileDataOffset, TileDataLength uint64
	InternalCompression            uint8
	TileCompression                uint8
	TileType                       uint8
	MinZoom, MaxZoom               uint8
	MinLonE7, MinLatE7             int32
	MaxLonE7, MaxLatE7             int32
	CenterZoom                     uint8
	CenterLonE7, CenterLatE7       int32
}

func parseHeader(b []byte) (pmHeader, error) {
	if len(b) < headerLen {
		return pmHeader{}, corrupt("short header (%d bytes)", len(b))
	}
	if string(b[0:7]) != "PMTiles" {
		return pmHeader{}, corrupt("bad magic")
	}
	if b[7] != 3 {
		return pmHeader{}, corrupt("spec version %d, want 3", b[7])
	}
	le := binary.LittleEndian
	i32 := func(o int) int32 { return int32(le.Uint32(b[o:])) } // #nosec G115 -- two's-complement field
	return pmHeader{
		RootOffset:          le.Uint64(b[8:]),
		RootLength:          le.Uint64(b[16:]),
		MetadataOffset:      le.Uint64(b[24:]),
		MetadataLength:      le.Uint64(b[32:]),
		LeafDirOffset:       le.Uint64(b[40:]),
		LeafDirLength:       le.Uint64(b[48:]),
		TileDataOffset:      le.Uint64(b[56:]),
		TileDataLength:      le.Uint64(b[64:]),
		InternalCompression: b[97],
		TileCompression:     b[98],
		TileType:            b[99],
		MinZoom:             b[100],
		MaxZoom:             b[101],
		MinLonE7:            i32(102),
		MinLatE7:            i32(106),
		MaxLonE7:            i32(110),
		MaxLatE7:            i32(114),
		CenterZoom:          b[118],
		CenterLonE7:         i32(119),
		CenterLatE7:         i32(123),
	}, nil
}

// within reports whether [off, off+length) lies inside [0, size), without
// computing off+length (which could wrap).
func within(off, length, size uint64) bool {
	return off <= size && length <= size-off
}

// validateHeader checks every section against the object size. fetched is
// how many bytes of the archive start are in hand (header + root).
func validateHeader(h pmHeader, size uint64, fetched int) error {
	// Spec: the root directory follows the header inside the first 16 KiB.
	if h.RootLength == 0 || h.RootOffset < headerLen || !within(h.RootOffset, h.RootLength, rootFetchLen) {
		return corrupt("root directory at %d+%d is outside the first %d bytes", h.RootOffset, h.RootLength, rootFetchLen)
	}
	if !within(h.RootOffset, h.RootLength, uint64(fetched)) { // #nosec G115 -- len is non-negative
		return corrupt("root directory at %d+%d runs past the end of the file", h.RootOffset, h.RootLength)
	}
	for _, s := range []struct {
		name      string
		off, size uint64
	}{
		{"metadata", h.MetadataOffset, h.MetadataLength},
		{"leaf directories", h.LeafDirOffset, h.LeafDirLength},
		{"tile data", h.TileDataOffset, h.TileDataLength},
	} {
		if s.size == 0 {
			continue
		}
		if s.off < headerLen || !within(s.off, s.size, size) {
			return corrupt("%s at %d+%d is outside the %d-byte file", s.name, s.off, s.size, size)
		}
	}
	if h.MinZoom > h.MaxZoom || h.MaxZoom > 30 {
		return corrupt("zoom range %d-%d", h.MinZoom, h.MaxZoom)
	}
	return nil
}

type pmEntry struct {
	TileID    uint64
	Offset    uint64
	Length    uint32
	RunLength uint32
}

// decompress inflates b, failing (rather than truncating) past limit bytes.
func decompress(b []byte, compression uint8, limit int64) ([]byte, error) {
	switch compression {
	case compNone, compUnknown:
		if int64(len(b)) > limit {
			return nil, corrupt("directory of %d bytes exceeds %d", len(b), limit)
		}
		return b, nil
	case compGzip:
		r, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, corrupt("gzip: %v", err)
		}
		defer r.Close()
		out, err := io.ReadAll(io.LimitReader(r, limit+1))
		if err != nil {
			return nil, corrupt("gzip: %v", err)
		}
		if int64(len(out)) > limit {
			return nil, corrupt("directory inflates past %d bytes", limit)
		}
		return out, nil
	default:
		return nil, corrupt("unsupported internal compression %d", compression)
	}
}

// parseDirectory decodes a directory, rejecting anything the spec forbids
// or that would overflow: entry counts the data can't hold, values beyond
// 32 bits, zero lengths, tile IDs that don't strictly increase, and offsets
// that wrap.
func parseDirectory(b []byte, compression uint8) ([]pmEntry, error) {
	raw, err := decompress(b, compression, maxDirDecoded)
	if err != nil {
		return nil, err
	}
	r := bytes.NewReader(raw)
	next := func(what string) (uint64, error) {
		v, err := binary.ReadUvarint(r)
		if err != nil {
			return 0, corrupt("directory %s: %v", what, err)
		}
		return v, nil
	}
	n, err := next("entry count")
	if err != nil {
		return nil, err
	}
	if n > uint64(len(raw)/minEntryVarint) {
		return nil, corrupt("directory claims %d entries in %d bytes", n, len(raw))
	}
	entries := make([]pmEntry, n)
	var last uint64
	for i := range entries {
		v, err := next("tile id")
		if err != nil {
			return nil, err
		}
		if i > 0 && v == 0 {
			return nil, corrupt("tile ids not strictly increasing at entry %d", i)
		}
		if v > math.MaxUint64-last {
			return nil, corrupt("tile id overflows at entry %d", i)
		}
		last += v
		entries[i].TileID = last
	}
	for i := range entries {
		v, err := next("run length")
		if err != nil {
			return nil, err
		}
		if v > math.MaxUint32 {
			return nil, corrupt("run length %d at entry %d", v, i)
		}
		entries[i].RunLength = uint32(v)
	}
	for i := range entries {
		v, err := next("length")
		if err != nil {
			return nil, err
		}
		if v == 0 || v > math.MaxUint32 {
			return nil, corrupt("length %d at entry %d", v, i)
		}
		entries[i].Length = uint32(v)
	}
	for i := range entries {
		v, err := next("offset")
		if err != nil {
			return nil, err
		}
		switch {
		case v == 0 && i > 0:
			prev := entries[i-1]
			if prev.Offset > math.MaxUint64-uint64(prev.Length) {
				return nil, corrupt("offset overflows at entry %d", i)
			}
			entries[i].Offset = prev.Offset + uint64(prev.Length)
		case v == 0:
			return nil, corrupt("first entry has offset 0 (contiguous)")
		default:
			entries[i].Offset = v - 1
		}
	}
	return entries, nil
}

// findTile returns the entry covering tileID: a tile run, or (RunLength 0)
// a pointer to a leaf directory.
func findTile(entries []pmEntry, tileID uint64) (pmEntry, bool) {
	m, n := 0, len(entries)-1
	for m <= n {
		k := (m + n) >> 1
		switch {
		case tileID > entries[k].TileID:
			m = k + 1
		case tileID < entries[k].TileID:
			n = k - 1
		default:
			return entries[k], true
		}
	}
	if n >= 0 {
		e := entries[n]
		if e.RunLength == 0 {
			return e, true
		}
		if tileID-e.TileID < uint64(e.RunLength) {
			return e, true
		}
	}
	return pmEntry{}, false
}

// zxyToID maps a tile address to its PMTiles tile ID: the count of tiles
// at lower zooms plus the tile's position on the Hilbert curve.
func zxyToID(z uint8, x, y uint32) uint64 {
	var acc uint64
	for t := uint8(0); t < z; t++ {
		acc += uint64(1) << (2 * t)
	}
	n := uint64(1) << z
	xx, yy := uint64(x), uint64(y)
	var d uint64
	for s := n / 2; s > 0; s /= 2 {
		var rx, ry uint64
		if xx&s > 0 {
			rx = 1
		}
		if yy&s > 0 {
			ry = 1
		}
		d += s * s * ((3 * rx) ^ ry)
		if ry == 0 {
			if rx == 1 {
				xx = n - 1 - xx
				yy = n - 1 - yy
			}
			xx, yy = yy, xx
		}
	}
	return acc + d
}

// archiveState is one version of the archive: its header, root directory,
// size and ETag. A replaced archive (new ETag) gets a new state.
type archiveState struct {
	h       pmHeader
	root    []pmEntry
	size    uint64
	etag    string
	version string // short, URL-safe form of etag
}

// archive serves tiles from one PMTiles object.
type archive struct {
	src  objectSource
	key  string
	hdr  *refresher[*archiveState]
	dirs *lru[[]pmEntry]
	sf   singleflight.Group // leaf directory fetches
}

const (
	headerTTL    = 5 * time.Minute  // re-check the archive's ETag this often
	headerRetry  = 30 * time.Second // after a failed header read
	readTimeout  = 15 * time.Second // one ranged read
	dirCacheCost = 2_000_000        // directory entries kept (~50 MB)
)

func newArchive(src objectSource, key string) *archive {
	a := &archive{src: src, key: key, dirs: newLRU[[]pmEntry](dirCacheCost)}
	a.hdr = newRefresher(headerTTL, headerRetry, readTimeout, a.loadState)
	return a
}

func (a *archive) loadState(ctx context.Context, prev *archiveState) (*archiveState, error) {
	b, obj, err := a.src.readRange(ctx, a.key, 0, rootFetchLen, "")
	if err != nil {
		return nil, err
	}
	if prev != nil && obj.etag != "" && obj.etag == prev.etag {
		return prev, nil
	}
	h, err := parseHeader(b)
	if err != nil {
		return nil, err
	}
	if err := validateHeader(h, obj.size, len(b)); err != nil {
		return nil, err
	}
	root, err := parseDirectory(b[h.RootOffset:h.RootOffset+h.RootLength], h.InternalCompression) // bounds checked by validateHeader
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(obj.etag))
	return &archiveState{h: h, root: root, size: obj.size, etag: obj.etag, version: hex.EncodeToString(sum[:])[:16]}, nil
}

var errOutOfRange = errors.New("zoom outside the archive")

// tile returns the tile's bytes, or nil when the archive has no tile there.
// A tile read that finds the archive replaced reloads it and retries once.
func (a *archive) tile(ctx context.Context, z uint8, x, y uint32) ([]byte, *archiveState, error) {
	for attempt := 0; ; attempt++ {
		st, err := a.hdr.get(ctx)
		if err != nil {
			return nil, nil, err
		}
		data, err := a.lookup(ctx, st, z, x, y)
		if errors.Is(err, errChanged) && attempt == 0 {
			if _, err := a.hdr.reload(ctx); err != nil {
				return nil, nil, err
			}
			continue
		}
		return data, st, err
	}
}

func (a *archive) lookup(ctx context.Context, st *archiveState, z uint8, x, y uint32) ([]byte, error) {
	if z < st.h.MinZoom || z > st.h.MaxZoom {
		return nil, errOutOfRange
	}
	id := zxyToID(z, x, y)
	dir := st.root
	for depth := 0; depth <= 3; depth++ {
		e, ok := findTile(dir, id)
		if !ok {
			return nil, nil
		}
		if e.RunLength > 0 {
			return a.tileData(ctx, st, e)
		}
		var err error
		if dir, err = a.leaf(ctx, st, e.Offset, e.Length); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// tileData reads one tile's bytes, after checking the entry lies inside the
// tile data section (and so inside the file).
func (a *archive) tileData(ctx context.Context, st *archiveState, e pmEntry) ([]byte, error) {
	if e.Length == 0 || e.Length > maxTileLen {
		return nil, corrupt("tile length %d", e.Length)
	}
	if !within(e.Offset, uint64(e.Length), st.h.TileDataLength) {
		return nil, corrupt("tile at %d+%d is outside the tile data", e.Offset, e.Length)
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	// TileDataOffset+TileDataLength <= size (validateHeader), so this sum
	// can't wrap and fits int64.
	b, _, err := a.src.readRange(rctx, a.key, int64(st.h.TileDataOffset+e.Offset), int64(e.Length), st.etag) // #nosec G115 -- bounded by the object size
	return b, err
}

func (a *archive) leaf(ctx context.Context, st *archiveState, off uint64, length uint32) ([]pmEntry, error) {
	if length == 0 || length > maxLeafLen {
		return nil, corrupt("leaf directory length %d", length)
	}
	if !within(off, uint64(length), st.h.LeafDirLength) {
		return nil, corrupt("leaf directory at %d+%d is outside the leaf section", off, length)
	}
	key := fmt.Sprintf("%s|%d|%d", st.etag, off, length)
	if d, ok := a.dirs.get(key); ok {
		return d, nil
	}
	// One fetch per directory however many requests want it; detached from
	// any one request so a cancelled caller doesn't fail the others.
	ch := a.sf.DoChan(key, func() (v any, err error) {
		defer func() {
			if p := recover(); p != nil {
				v, err = nil, fmt.Errorf("pmtiles: leaf directory: panic: %v", p)
			}
		}()
		rctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		b, _, err := a.src.readRange(rctx, a.key, int64(st.h.LeafDirOffset+off), int64(length), st.etag) // #nosec G115 -- bounded by the object size
		if err != nil {
			return nil, err
		}
		d, err := parseDirectory(b, st.h.InternalCompression)
		if err != nil {
			return nil, err
		}
		a.dirs.put(key, d, len(d))
		return d, nil
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.([]pmEntry), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// contentEncoding is the HTTP Content-Encoding for the archive's tiles.
func contentEncoding(c uint8) string {
	switch c {
	case compGzip:
		return "gzip"
	case compBrotli:
		return "br"
	case compZstd:
		return "zstd"
	}
	return ""
}
