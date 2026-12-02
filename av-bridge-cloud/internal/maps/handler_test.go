package maps

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serializeDir encodes a PMTiles v3 directory (optionally gzipped).
func serializeDir(entries []pmEntry, gz bool) []byte {
	var b bytes.Buffer
	put := func(v uint64) {
		var tmp [binary.MaxVarintLen64]byte
		b.Write(tmp[:binary.PutUvarint(tmp[:], v)])
	}
	put(uint64(len(entries)))
	var last uint64
	for _, e := range entries {
		put(e.TileID - last)
		last = e.TileID
	}
	for _, e := range entries {
		put(uint64(e.RunLength))
	}
	for _, e := range entries {
		put(uint64(e.Length))
	}
	for i, e := range entries {
		if i > 0 && e.Offset == entries[i-1].Offset+uint64(entries[i-1].Length) {
			put(0)
		} else {
			put(e.Offset + 1)
		}
	}
	if !gz {
		return b.Bytes()
	}
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, _ = w.Write(b.Bytes())
	_ = w.Close()
	return z.Bytes()
}

// writeTestArchive writes a PMTiles v3 archive (zooms 0-2, gzip internal
// compression) whose root directory points at one leaf directory holding
// two tiles: 1/0/0 = tileBody and 2/1/1 = "second-tile". tileBody's
// length changes the file, so rewriting it with another body gives a new
// ETag.
func writeTestArchive(t *testing.T, path string, tileBody []byte) {
	t.Helper()
	writeTestArchiveComp(t, path, tileBody, []byte("second-tile"), compNone)
}

// writeTestArchiveComp is writeTestArchive with the tile bodies stored as
// given and the header's tile compression set to tileComp.
func writeTestArchiveComp(t *testing.T, path string, tileBody, second []byte, tileComp uint8) {
	t.Helper()
	leaf := serializeDir([]pmEntry{
		{TileID: zxyToID(1, 0, 0), Offset: 0, Length: uint32(len(tileBody)), RunLength: 1},
		{TileID: zxyToID(2, 1, 1), Offset: uint64(len(tileBody)), Length: uint32(len(second)), RunLength: 1},
	}, true)
	root := serializeDir([]pmEntry{
		{TileID: 0, Offset: 0, Length: uint32(len(leaf)), RunLength: 0},
	}, true)
	meta := []byte(`{"name":"test"}`)
	rootOff := uint64(headerLen)
	metaOff := rootOff + uint64(len(root))
	leafOff := metaOff + uint64(len(meta))
	dataOff := leafOff + uint64(len(leaf))

	h := make([]byte, headerLen)
	copy(h, "PMTiles")
	h[7] = 3
	le := binary.LittleEndian
	le.PutUint64(h[8:], rootOff)
	le.PutUint64(h[16:], uint64(len(root)))
	le.PutUint64(h[24:], metaOff)
	le.PutUint64(h[32:], uint64(len(meta)))
	le.PutUint64(h[40:], leafOff)
	le.PutUint64(h[48:], uint64(len(leaf)))
	le.PutUint64(h[56:], dataOff)
	le.PutUint64(h[64:], uint64(len(tileBody)+len(second)))
	h[96] = 1 // clustered
	h[97] = compGzip
	h[98] = tileComp
	h[99] = tileTypeMVT
	h[100], h[101] = 0, 2
	putI32 := func(o int, v int32) { le.PutUint32(h[o:], uint32(v)) }
	putI32(102, -86500000)
	putI32(106, 498000000)
	putI32(110, 18000000)
	putI32(114, 609000000)
	h[118] = 1
	putI32(119, -20000000)
	putI32(123, 540000000)

	var b bytes.Buffer
	b.Write(h)
	b.Write(root)
	b.Write(meta)
	b.Write(leaf)
	b.Write(tileBody)
	b.Write(second)
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newTestMux(h *Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/maps/tiles.json", h.TileJSON)
	mux.HandleFunc("GET /api/v1/maps/tiles/{z}/{x}/{file}", h.Tile)
	mux.HandleFunc("GET /api/v1/maps/postcode", h.Postcode)
	return mux
}

func get(t *testing.T, mux http.Handler, url string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	return rec
}

func TestTilesFromLocalArchive(t *testing.T) {
	dir := t.TempDir()
	tile := []byte("fake-mvt-bytes")
	writeTestArchive(t, filepath.Join(dir, "uk.pmtiles"), tile)
	mux := newTestMux(New(Config{LocalDir: dir}, quietLog()))

	rec := get(t, mux, "/api/v1/maps/tiles.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("tiles.json: %d %s", rec.Code, rec.Body)
	}
	var tj struct {
		Version     string    `json:"version"`
		Tiles       []string  `json:"tiles"`
		MinZoom     int       `json:"minzoom"`
		MaxZoom     int       `json:"maxzoom"`
		Bounds      []float64 `json:"bounds"`
		Attribution string    `json:"attribution"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tj); err != nil {
		t.Fatal(err)
	}
	if tj.Version == "" || tj.MaxZoom != 2 || len(tj.Bounds) != 4 || tj.Bounds[0] != -8.65 || !strings.Contains(tj.Attribution, "OpenStreetMap") {
		t.Fatalf("tiles.json = %+v", tj)
	}
	if len(tj.Tiles) != 1 || !strings.HasSuffix(tj.Tiles[0], "{z}/{x}/{y}.mvt?v="+tj.Version) {
		t.Fatalf("tile URL = %v", tj.Tiles)
	}

	// Current version: immutable.
	rec = get(t, mux, "/api/v1/maps/tiles/1/0/0.mvt?v="+tj.Version)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), tile) {
		t.Fatalf("tile: %d %q", rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("Cache-Control = %q, want immutable", cc)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-protobuf" {
		t.Errorf("Content-Type = %q", ct)
	}
	etag := rec.Header().Get("ETag")

	// Conditional request.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/maps/tiles/1/0/0.mvt?v="+tj.Version, nil)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Errorf("If-None-Match: %d, want 304", rec.Code)
	}

	// Stale or missing version: short-lived.
	rec = get(t, mux, "/api/v1/maps/tiles/1/0/0.mvt?v=old")
	if rec.Code != http.StatusOK || strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("stale version: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// A tile reached through the leaf directory.
	rec = get(t, mux, "/api/v1/maps/tiles/2/1/1.mvt")
	if rec.Code != http.StatusOK || rec.Body.String() != "second-tile" {
		t.Errorf("leaf tile: %d %q", rec.Code, rec.Body)
	}

	// A tile the archive doesn't hold: empty.
	if rec = get(t, mux, "/api/v1/maps/tiles/1/1/1.mvt"); rec.Code != http.StatusNoContent {
		t.Errorf("missing tile: %d", rec.Code)
	}
	// Beyond maxzoom: not found.
	if rec = get(t, mux, "/api/v1/maps/tiles/3/0/0.mvt"); rec.Code != http.StatusNotFound {
		t.Errorf("z3: %d", rec.Code)
	}
	// Malformed addresses.
	for _, u := range []string{
		"/api/v1/maps/tiles/1/0/0.png",
		"/api/v1/maps/tiles/1/2/0.mvt", // x out of range at z1
		"/api/v1/maps/tiles/a/0/0.mvt",
		"/api/v1/maps/tiles/31/0/0.mvt",
		"/api/v1/maps/tiles/1/0/-1.mvt",
	} {
		if rec = get(t, mux, u); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", u, rec.Code)
		}
	}
}

// Archives store tiles gzipped (the real UK extract does). The handler must
// serve them decoded and without Content-Encoding: proxies in front of the
// API (Next.js rewrites on Amplify) decode gzip but can keep the header,
// which left the UAT map blank.
func TestGzipTilesServedDecoded(t *testing.T) {
	dir := t.TempDir()
	plain := []byte("plain-mvt-bytes")
	gz := func(b []byte) []byte {
		var z bytes.Buffer
		w := gzip.NewWriter(&z)
		_, _ = w.Write(b)
		_ = w.Close()
		return z.Bytes()
	}
	writeTestArchiveComp(t, filepath.Join(dir, "uk.pmtiles"), gz(plain), gz([]byte("second-tile")), compGzip)
	mux := newTestMux(New(Config{LocalDir: dir}, quietLog()))

	for url, want := range map[string]string{
		"/api/v1/maps/tiles/1/0/0.mvt": string(plain),
		"/api/v1/maps/tiles/2/1/1.mvt": "second-tile",
	} {
		rec := get(t, mux, url)
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", url, rec.Code, rec.Body, want)
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "" {
			t.Errorf("%s: Content-Encoding = %q, want none", url, ce)
		}
	}
}

func TestMapsNotConfigured(t *testing.T) {
	mux := newTestMux(New(Config{}, quietLog()))
	for _, u := range []string{"/api/v1/maps/tiles.json", "/api/v1/maps/tiles/0/0/0.mvt"} {
		if rec := get(t, mux, u); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", u, rec.Code)
		}
	}
	if rec := get(t, mux, "/api/v1/maps/postcode?q=SW1A1AA"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("postcode: %d, want 503", rec.Code)
	}
}

func TestMapsArchiveMissing(t *testing.T) {
	mux := newTestMux(New(Config{LocalDir: t.TempDir()}, quietLog()))
	if rec := get(t, mux, "/api/v1/maps/tiles.json"); rec.Code != http.StatusNotFound {
		t.Errorf("tiles.json with no archive: %d, want 404", rec.Code)
	}
}

func TestPostcodeEndpoint(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	if _, err := WriteIndex(&buf, []PostcodeRecord{{"SW1A1AA", 51.501009, -0.141588}, {"M11AE", 53.48, -2.23}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "postcodes-gb.bin"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	h := New(Config{LocalDir: dir}, quietLog())
	mux := newTestMux(h)

	rec := get(t, mux, "/api/v1/maps/postcode?q=sw1a+1aa")
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got struct {
		Postcode string  `json:"postcode"`
		Lat      float64 `json:"lat"`
		Lon      float64 `json:"lon"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Postcode != "SW1A 1AA" || got.Lat != 51.501009 || got.Lon != -0.141588 {
		t.Fatalf("got %+v", got)
	}

	cases := map[string]struct {
		status int
		code   string
	}{
		"/api/v1/maps/postcode?q=SW1A1AB": {404, "not_found"},
		"/api/v1/maps/postcode?q=BT1+1AA": {404, "northern_ireland"},
		"/api/v1/maps/postcode?q=hello":   {400, "invalid_postcode"},
		"/api/v1/maps/postcode?q=SW1A":    {400, "incomplete_postcode"},
		"/api/v1/maps/postcode?q=m1":      {400, "incomplete_postcode"},
		"/api/v1/maps/postcode":           {400, "invalid_postcode"},
	}
	for u, want := range cases {
		rec := get(t, mux, u)
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != want.status || body["error"] != want.code {
			t.Errorf("%s: %d %v, want %d %s", u, rec.Code, body, want.status, want.code)
		}
	}
}

func TestPostcodeIndexMissingIs503(t *testing.T) {
	h := New(Config{LocalDir: t.TempDir()}, quietLog())
	if rec := get(t, newTestMux(h), "/api/v1/maps/postcode?q=SW1A1AA"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("%d, want 503", rec.Code)
	}
}
