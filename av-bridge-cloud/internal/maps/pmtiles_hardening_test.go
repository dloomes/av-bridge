package maps

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// rawDir encodes directory fields exactly as given (no validation), so tests
// can build directories the spec forbids.
func rawDir(count uint64, ids, runs, lens, offs []uint64) []byte {
	var b bytes.Buffer
	put := func(v uint64) {
		var tmp [binary.MaxVarintLen64]byte
		b.Write(tmp[:binary.PutUvarint(tmp[:], v)])
	}
	put(count)
	for _, group := range [][]uint64{ids, runs, lens, offs} {
		for _, v := range group {
			put(v)
		}
	}
	return b.Bytes()
}

// craftArchive builds an archive with the given root directory, leaf
// section and tile data, then lets mutate rewrite header fields.
func craftArchive(root, leaves, data []byte, mutate func(h []byte)) []byte {
	h := make([]byte, headerLen)
	copy(h, "PMTiles")
	h[7] = 3
	le := binary.LittleEndian
	rootOff := uint64(headerLen)
	leafOff := rootOff + uint64(len(root))
	dataOff := leafOff + uint64(len(leaves))
	le.PutUint64(h[8:], rootOff)
	le.PutUint64(h[16:], uint64(len(root)))
	le.PutUint64(h[40:], leafOff)
	le.PutUint64(h[48:], uint64(len(leaves)))
	le.PutUint64(h[56:], dataOff)
	le.PutUint64(h[64:], uint64(len(data)))
	h[97], h[98], h[99] = compNone, compNone, tileTypeMVT
	h[100], h[101] = 0, 2
	if mutate != nil {
		mutate(h)
	}
	var b bytes.Buffer
	b.Write(h)
	b.Write(root)
	b.Write(leaves)
	b.Write(data)
	return b.Bytes()
}

func archiveFrom(t *testing.T, file []byte) *archive {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.pmtiles"), file, 0o600); err != nil {
		t.Fatal(err)
	}
	return newArchive(localSource{dir: dir}, "a.pmtiles")
}

func wantCorrupt(t *testing.T, name string, err error) {
	t.Helper()
	if !errors.Is(err, errCorrupt) {
		t.Errorf("%s: err = %v, want errCorrupt", name, err)
	}
}

func TestHeaderBoundsRejected(t *testing.T) {
	root := serializeDir([]pmEntry{{TileID: 1, Offset: 0, Length: 4, RunLength: 1}}, false)
	data := []byte("tile")
	le := binary.LittleEndian
	cases := map[string]func(h []byte){
		"root offset+length wraps": func(h []byte) {
			le.PutUint64(h[8:], math.MaxUint64-10)
			le.PutUint64(h[16:], 100)
		},
		"root length wraps from a valid offset": func(h []byte) { le.PutUint64(h[16:], math.MaxUint64) },
		"root inside the header":                func(h []byte) { le.PutUint64(h[8:], 10) },
		"root beyond 16 KiB":                    func(h []byte) { le.PutUint64(h[8:], 20000) },
		"root past end of file":                 func(h []byte) { le.PutUint64(h[16:], 5000) },
		"root length zero":                      func(h []byte) { le.PutUint64(h[16:], 0) },
		"metadata past end of file": func(h []byte) {
			le.PutUint64(h[24:], 200)
			le.PutUint64(h[32:], math.MaxUint64-100)
		},
		"leaf section wraps": func(h []byte) {
			le.PutUint64(h[40:], math.MaxUint64)
			le.PutUint64(h[48:], 2)
		},
		"tile data past end of file": func(h []byte) { le.PutUint64(h[64:], 1<<40) },
		"tile data inside header":    func(h []byte) { le.PutUint64(h[56:], 3) },
		"zoom range inverted":        func(h []byte) { h[100], h[101] = 5, 2 },
	}
	for name, mutate := range cases {
		a := archiveFrom(t, craftArchive(root, nil, data, mutate))
		_, err := a.hdr.get(context.Background())
		wantCorrupt(t, name, err)
	}
	// Sanity: unmutated, it loads and serves the tile.
	a := archiveFrom(t, craftArchive(root, nil, data, nil))
	b, _, err := a.tile(context.Background(), 1, 0, 0)
	if err != nil || string(b) != "tile" {
		t.Fatalf("valid archive: %q %v", b, err)
	}
}

func TestTileAndLeafReadsBounded(t *testing.T) {
	ctx := context.Background()
	data := []byte("tile-bytes")
	cases := map[string]pmEntry{
		"tile longer than 4 MiB":           {TileID: 1, Offset: 0, Length: maxTileLen + 1, RunLength: 1},
		"tile past the tile data section":  {TileID: 1, Offset: 5, Length: 10, RunLength: 1},
		"tile offset far past the section": {TileID: 1, Offset: math.MaxUint64 - 3, Length: 10, RunLength: 1},
		"leaf longer than 16 MiB":          {TileID: 1, Offset: 0, Length: maxLeafLen + 1, RunLength: 0},
		"leaf past the leaf section":       {TileID: 1, Offset: 0, Length: 50, RunLength: 0},
		"leaf offset far past the section": {TileID: 1, Offset: math.MaxUint64 - 1, Length: 3, RunLength: 0},
	}
	for name, e := range cases {
		root := serializeDir([]pmEntry{e}, false)
		a := archiveFrom(t, craftArchive(root, []byte("tiny"), data, nil))
		_, _, err := a.tile(ctx, 1, 0, 0)
		wantCorrupt(t, name, err)
	}
	// Zero length is refused at the read too (parseDirectory already
	// rejects it in stored directories).
	st := &archiveState{h: pmHeader{TileDataLength: 100, LeafDirLength: 100}}
	a := &archive{}
	_, err := a.tileData(ctx, st, pmEntry{Length: 0, RunLength: 1})
	wantCorrupt(t, "zero-length tile", err)
	_, err = a.leaf(ctx, st, 0, 0)
	wantCorrupt(t, "zero-length leaf", err)
}

func TestDirectoriesRejected(t *testing.T) {
	cases := map[string][]byte{
		"more entries than bytes allow": rawDir(1000, []uint64{1}, []uint64{1}, []uint64{1}, []uint64{1}),
		"run length above 32 bits":      rawDir(1, []uint64{1}, []uint64{1 << 32}, []uint64{1}, []uint64{1}),
		"length above 32 bits":          rawDir(1, []uint64{1}, []uint64{1}, []uint64{1 << 32}, []uint64{1}),
		"length zero":                   rawDir(1, []uint64{1}, []uint64{1}, []uint64{0}, []uint64{1}),
		"tile ids not increasing":       rawDir(2, []uint64{5, 0}, []uint64{1, 1}, []uint64{1, 1}, []uint64{1, 2}),
		"tile id overflows":             rawDir(2, []uint64{math.MaxUint64, 1}, []uint64{1, 1}, []uint64{1, 1}, []uint64{1, 2}),
		"contiguous offset overflows": rawDir(2, []uint64{1, 1}, []uint64{1, 1},
			[]uint64{math.MaxUint32, 1}, []uint64{math.MaxUint64, 0}),
		"first offset contiguous": rawDir(1, []uint64{1}, []uint64{1}, []uint64{1}, []uint64{0}),
		"truncated":               rawDir(3, []uint64{1, 1}, nil, nil, nil),
	}
	for name, raw := range cases {
		_, err := parseDirectory(raw, compNone)
		wantCorrupt(t, name, err)
	}
	if _, err := parseDirectory([]byte{1, 2, 3}, 9); !errors.Is(err, errCorrupt) {
		t.Error("unknown compression accepted")
	}
}

func TestGzipCapFailsInsteadOfTruncating(t *testing.T) {
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, _ = w.Write(bytes.Repeat([]byte{0}, 4096))
	_ = w.Close()
	if _, err := decompress(z.Bytes(), compGzip, 4095); !errors.Is(err, errCorrupt) {
		t.Errorf("over-limit gzip: %v, want errCorrupt", err)
	}
	out, err := decompress(z.Bytes(), compGzip, 4096)
	if err != nil || len(out) != 4096 {
		t.Errorf("at-limit gzip: %d bytes, %v", len(out), err)
	}
	// A directory that inflates past the directory cap.
	z.Reset()
	w = gzip.NewWriter(&z)
	_, _ = w.Write(bytes.Repeat([]byte{0}, maxDirDecoded+1))
	_ = w.Close()
	if _, err := parseDirectory(z.Bytes(), compGzip); !errors.Is(err, errCorrupt) {
		t.Errorf("directory bomb: %v, want errCorrupt", err)
	}
	if _, err := decompress([]byte("not gzip"), compGzip, 100); !errors.Is(err, errCorrupt) {
		t.Errorf("bad gzip: %v", err)
	}
}

func TestRefresherRecoversPanic(t *testing.T) {
	r := newRefresher(time.Minute, time.Minute, time.Second, func(ctx context.Context, _ int) (int, error) {
		var s []int
		return s[3], nil // index out of range
	})
	if _, err := r.get(context.Background()); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("err = %v, want a recovered panic", err)
	}
}

// fakeS3 answers GetObject for one key with a handler chosen per test.
func fakeS3(t *testing.T, h http.HandlerFunc) *s3Source {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region:       "eu-west-2",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  aws.AnonymousCredentials{},
	})
	return &s3Source{client: client, bucket: "maps"}
}

func TestS3RangeReadChecks(t *testing.T) {
	ctx := context.Background()
	body := []byte("0123456789")

	// Ignores Range and sends the whole object with 200: refused.
	src := fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"e1"`)
		_, _ = w.Write(body)
	})
	if _, _, err := src.readRange(ctx, "k", 0, 4, ""); err == nil || !strings.Contains(err.Error(), "want 206") {
		t.Errorf("200 to a range read: %v", err)
	}

	// 206 with more bytes than asked for: refused.
	src = fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"e1"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-3/%d", len(body)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body)
	})
	if _, _, err := src.readRange(ctx, "k", 0, 4, ""); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("oversized 206: %v", err)
	}

	// A proper 206: data, ETag and the whole object's size.
	src = fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=2-5" {
			t.Errorf("Range = %q", r.Header.Get("Range"))
		}
		w.Header().Set("ETag", `"e1"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 2-5/%d", len(body)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(body[2:6])
	})
	b, info, err := src.readRange(ctx, "k", 2, 4, "")
	if err != nil || string(b) != "2345" || info.etag != `"e1"` || info.size != uint64(len(body)) {
		t.Errorf("good 206: %q %+v %v", b, info, err)
	}

	// If-Match failure maps to errChanged; missing key to errNotFound.
	src = fakeS3(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Match") != "" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
	})
	if _, _, err := src.readRange(ctx, "k", 0, 4, `"old"`); !errors.Is(err, errChanged) {
		t.Errorf("412: %v, want errChanged", err)
	}
	if _, _, err := src.readRange(ctx, "k", 0, 4, ""); !errors.Is(err, errNotFound) {
		t.Errorf("404: %v, want errNotFound", err)
	}
}

func TestContentRangeTotal(t *testing.T) {
	if n, err := contentRangeTotal("bytes 0-16383/1490061054"); err != nil || n != 1490061054 {
		t.Errorf("good: %d %v", n, err)
	}
	for _, bad := range []string{"", "bytes 0-1/*", "items 0-1/5", "bytes 0-1/-5", "bytes 0-1/99999999999999999999"} {
		if _, err := contentRangeTotal(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
