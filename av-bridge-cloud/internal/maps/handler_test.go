package maps

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/protomaps/go-pmtiles/pmtiles"
)

// writeTestArchive writes a minimal PMTiles v3 archive holding one tile,
// 1/0/0 at zooms 0-2, whose bytes are tileBody.
func writeTestArchive(t *testing.T, path string, tileBody []byte) {
	t.Helper()
	root := pmtiles.SerializeEntries([]pmtiles.EntryV3{
		{TileID: pmtiles.ZxyToID(1, 0, 0), Offset: 0, Length: uint32(len(tileBody)), RunLength: 1},
	}, pmtiles.NoCompression)
	meta := []byte(`{"name":"test"}`)
	h := pmtiles.HeaderV3{
		SpecVersion:         3,
		RootOffset:          pmtiles.HeaderV3LenBytes,
		RootLength:          uint64(len(root)),
		MetadataOffset:      pmtiles.HeaderV3LenBytes + uint64(len(root)),
		MetadataLength:      uint64(len(meta)),
		LeafDirectoryOffset: pmtiles.HeaderV3LenBytes + uint64(len(root)) + uint64(len(meta)),
		TileDataOffset:      pmtiles.HeaderV3LenBytes + uint64(len(root)) + uint64(len(meta)),
		TileDataLength:      uint64(len(tileBody)),
		AddressedTilesCount: 1,
		TileEntriesCount:    1,
		TileContentsCount:   1,
		Clustered:           true,
		InternalCompression: pmtiles.NoCompression,
		TileCompression:     pmtiles.NoCompression,
		TileType:            pmtiles.Mvt,
		MinZoom:             0,
		MaxZoom:             2,
		MinLonE7:            -86500000,
		MinLatE7:            498000000,
		MaxLonE7:            18000000,
		MaxLatE7:            609000000,
		CenterZoom:          1,
		CenterLonE7:         -20000000,
		CenterLatE7:         540000000,
	}
	var b bytes.Buffer
	b.Write(pmtiles.SerializeHeader(h))
	b.Write(root)
	b.Write(meta)
	b.Write(tileBody)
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
