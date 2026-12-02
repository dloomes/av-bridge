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
	"time"

	"golang.org/x/sync/singleflight"
)

// A minimal PMTiles v3 reader (https://github.com/protomaps/PMTiles/blob/main/spec/v3/spec.md):
// the fixed 127-byte header, varint-encoded directories (root + leaves),
// FindTile and a ranged read of the tile bytes. Just what serving one
// archive needs; no writing, no metadata.

const (
	headerLen = 127
	// rootFetchLen is how much of the archive start is read to get the
	// header and the root directory (the spec keeps both in the first 16 KiB).
	rootFetchLen = 16384
)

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
		return pmHeader{}, errors.New("pmtiles: short header")
	}
	if string(b[0:7]) != "PMTiles" {
		return pmHeader{}, errors.New("pmtiles: bad magic")
	}
	if b[7] != 3 {
		return pmHeader{}, fmt.Errorf("pmtiles: spec version %d, want 3", b[7])
	}
	le := binary.LittleEndian
	i32 := func(o int) int32 { return int32(le.Uint32(b[o:])) } // #nosec G115 -- two's-complement field
	return pmHeader{
		RootOffset:          le.Uint64(b[8:]),
		RootLength:          le.Uint64(b[16:]),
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

type pmEntry struct {
	TileID    uint64
	Offset    uint64
	Length    uint32
	RunLength uint32
}

// maxDirEntries guards against a corrupt directory asking for a huge slice.
const maxDirEntries = 10_000_000

func decompress(b []byte, compression uint8) ([]byte, error) {
	switch compression {
	case compNone, compUnknown:
		return b, nil
	case compGzip:
		r, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		defer r.Close()
		// Directories are a few MB at most; cap to stop a gzip bomb.
		return io.ReadAll(io.LimitReader(r, 64<<20))
	default:
		return nil, fmt.Errorf("pmtiles: unsupported internal compression %d", compression)
	}
}

func parseDirectory(b []byte, compression uint8) ([]pmEntry, error) {
	raw, err := decompress(b, compression)
	if err != nil {
		return nil, err
	}
	r := bytes.NewReader(raw)
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("pmtiles: directory: %w", err)
	}
	if n > maxDirEntries || n > uint64(len(raw)) {
		return nil, fmt.Errorf("pmtiles: directory claims %d entries", n)
	}
	entries := make([]pmEntry, n)
	var last uint64
	for i := range entries {
		v, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		last += v
		entries[i].TileID = last
	}
	for i := range entries {
		v, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		entries[i].RunLength = uint32(v) // #nosec G115 -- spec: u32
	}
	for i := range entries {
		v, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		entries[i].Length = uint32(v) // #nosec G115 -- spec: u32
	}
	for i := range entries {
		v, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		if v == 0 && i > 0 {
			entries[i].Offset = entries[i-1].Offset + uint64(entries[i-1].Length)
		} else {
			if v == 0 {
				return nil, errors.New("pmtiles: first entry offset 0 is invalid")
			}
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

// archiveState is one version of the archive: its header, root directory
// and ETag. A replaced archive (new ETag) gets a new state.
type archiveState struct {
	h       pmHeader
	root    []pmEntry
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
	b, etag, err := a.src.readRange(ctx, a.key, 0, rootFetchLen, "")
	if err != nil {
		return nil, err
	}
	if prev != nil && etag != "" && etag == prev.etag {
		return prev, nil
	}
	h, err := parseHeader(b)
	if err != nil {
		return nil, err
	}
	var rootBytes []byte
	if end := h.RootOffset + h.RootLength; end <= uint64(len(b)) {
		rootBytes = b[h.RootOffset:end]
	} else {
		if h.RootLength > 16<<20 {
			return nil, errors.New("pmtiles: root directory too large")
		}
		rootBytes, _, err = a.src.readRange(ctx, a.key, int64(h.RootOffset), int64(h.RootLength), etag) // #nosec G115 -- bounded above
		if err != nil {
			return nil, err
		}
	}
	root, err := parseDirectory(rootBytes, h.InternalCompression)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(etag))
	return &archiveState{h: h, root: root, etag: etag, version: hex.EncodeToString(sum[:])[:16]}, nil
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
			rctx, cancel := context.WithTimeout(ctx, readTimeout)
			defer cancel()
			b, _, err := a.src.readRange(rctx, a.key, int64(st.h.TileDataOffset+e.Offset), int64(e.Length), st.etag) // #nosec G115 -- archive offsets fit int64
			return b, err
		}
		var err error
		if dir, err = a.leaf(ctx, st, e.Offset, e.Length); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (a *archive) leaf(ctx context.Context, st *archiveState, off uint64, length uint32) ([]pmEntry, error) {
	key := fmt.Sprintf("%s|%d|%d", st.etag, off, length)
	if d, ok := a.dirs.get(key); ok {
		return d, nil
	}
	// One fetch per directory however many requests want it; detached from
	// any one request so a cancelled caller doesn't fail the others.
	ch := a.sf.DoChan(key, func() (any, error) {
		rctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		b, _, err := a.src.readRange(rctx, a.key, int64(st.h.LeafDirOffset+off), int64(length), st.etag) // #nosec G115 -- archive offsets fit int64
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
