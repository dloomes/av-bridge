package maps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Reference tile IDs from the go-pmtiles implementation.
func TestZxyToID(t *testing.T) {
	for _, c := range [][4]uint64{
		{0, 0, 0, 0}, {1, 0, 0, 1}, {1, 0, 1, 2}, {1, 1, 1, 3}, {1, 1, 0, 4},
		{3, 5, 2, 76}, {10, 511, 340, 506810}, {14, 8185, 5448, 129743574},
		{15, 32767, 0, 1431655764}, {20, 523000, 349000, 531428743807},
	} {
		if got := zxyToID(uint8(c[0]), uint32(c[1]), uint32(c[2])); got != c[3] {
			t.Errorf("zxyToID(%d,%d,%d) = %d, want %d", c[0], c[1], c[2], got, c[3])
		}
	}
}

func TestDirectoryRoundTripAndFind(t *testing.T) {
	in := []pmEntry{
		{TileID: 5, Offset: 0, Length: 10, RunLength: 1},
		{TileID: 6, Offset: 10, Length: 20, RunLength: 3},  // covers 6-8
		{TileID: 20, Offset: 500, Length: 7, RunLength: 0}, // leaf pointer
	}
	for _, gz := range []bool{false, true} {
		comp := uint8(compNone)
		if gz {
			comp = compGzip
		}
		got, err := parseDirectory(serializeDir(in, gz), comp)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(in) {
			t.Fatalf("got %d entries", len(got))
		}
		for i := range in {
			if got[i] != in[i] {
				t.Errorf("gz=%v entry %d = %+v, want %+v", gz, i, got[i], in[i])
			}
		}
	}
	cases := []struct {
		id   uint64
		want uint64 // TileID of the entry found; 0 = none
	}{{4, 0}, {5, 5}, {6, 6}, {8, 6}, {9, 0}, {20, 20}, {1000, 20}}
	for _, c := range cases {
		e, ok := findTile(in, c.id)
		if (c.want == 0) == ok || (ok && e.TileID != c.want) {
			t.Errorf("findTile(%d) = %+v %v, want %d", c.id, e, ok, c.want)
		}
	}
	if _, err := parseDirectory([]byte{0xff, 0xff, 0xff, 0xff, 0x0f}, compNone); err == nil {
		t.Error("corrupt directory accepted")
	}
}

func TestLRUBounded(t *testing.T) {
	c := newLRU[int](10)
	c.put("a", 1, 4)
	c.put("b", 2, 4)
	if _, ok := c.get("a"); !ok { // a is now most recent
		t.Fatal("a missing")
	}
	c.put("c", 3, 4) // over budget: evicts b (least recent)
	if _, ok := c.get("b"); ok {
		t.Error("b should be evicted")
	}
	if _, ok := c.get("a"); !ok {
		t.Error("a should remain")
	}
	if c.len() != 2 {
		t.Errorf("len = %d", c.len())
	}
}

// A failed refresh keeps serving the last good value.
func TestRefresherServesLastGoodOnFailure(t *testing.T) {
	var fail atomic.Bool
	r := newRefresher(time.Millisecond, time.Millisecond, time.Second, func(ctx context.Context, prev int) (int, error) {
		if fail.Load() {
			return 0, errors.New("storage down")
		}
		return prev + 1, nil
	})
	ctx := context.Background()
	if v, err := r.get(ctx); err != nil || v != 1 {
		t.Fatalf("first get = %d, %v", v, err)
	}
	fail.Store(true)
	time.Sleep(5 * time.Millisecond)
	for i := 0; i < 5; i++ {
		if v, err := r.get(ctx); err != nil || v != 1 {
			t.Fatalf("get during failure = %d, %v", v, err)
		}
		time.Sleep(3 * time.Millisecond)
	}
	if _, err := r.reload(ctx); err == nil {
		t.Fatal("reload should report the failure")
	}
	if v, err := r.get(ctx); err != nil || v != 1 {
		t.Fatalf("after failed reload = %d, %v", v, err)
	}
	fail.Store(false)
	// A background reload may be in flight; reload joins or follows it.
	time.Sleep(5 * time.Millisecond)
	if v, err := r.reload(ctx); err != nil || v < 2 {
		t.Fatalf("recovered reload = %d, %v", v, err)
	}
}

// A first load that fails isn't retried until the retry interval passes,
// and a caller's context bounds its wait.
func TestRefresherFirstLoad(t *testing.T) {
	release := make(chan struct{})
	r := newRefresher(time.Minute, time.Minute, time.Second, func(ctx context.Context, _ string) (string, error) {
		<-release
		return "", errors.New("nope")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := r.get(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline, got %v", err)
	}
	close(release)
	time.Sleep(20 * time.Millisecond)
	if _, err := r.get(context.Background()); err == nil || err.Error() != "nope" {
		t.Fatalf("want cached failure, got %v", err)
	}
}

// Replacing the archive (new ETag) is picked up by the next tile read.
func TestArchiveReloadsOnETagChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "uk.pmtiles")
	writeTestArchive(t, path, []byte("first"))
	mux := newTestMux(New(Config{LocalDir: dir}, quietLog()))
	if rec := get(t, mux, "/api/v1/maps/tiles/1/0/0.mvt"); rec.Body.String() != "first" {
		t.Fatalf("first: %d %q", rec.Code, rec.Body)
	}
	v1 := tileJSONVersion(t, mux)

	writeTestArchive(t, path, []byte("replacement"))
	// Make sure the modification time moves on coarse filesystems.
	later := time.Now().Add(time.Second)
	_ = os.Chtimes(path, later, later)

	if rec := get(t, mux, "/api/v1/maps/tiles/1/0/0.mvt"); rec.Body.String() != "replacement" {
		t.Fatalf("after replace: %d %q", rec.Code, rec.Body)
	}
	if v2 := tileJSONVersion(t, mux); v2 == v1 {
		t.Errorf("version unchanged after replace: %s", v2)
	}
}

func tileJSONVersion(t *testing.T, mux http.Handler) string {
	t.Helper()
	rec := get(t, mux, "/api/v1/maps/tiles.json")
	var tj struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tj); err != nil || tj.Version == "" {
		t.Fatalf("tiles.json: %d %s", rec.Code, rec.Body)
	}
	return tj.Version
}

// The postcode index reloads when its file changes.
func TestPostcodeIndexReloadsOnETagChange(t *testing.T) {
	dir := t.TempDir()
	write := func(recs []PostcodeRecord, mod time.Time) {
		f, err := os.Create(filepath.Join(dir, "postcodes-gb.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := WriteIndex(f, recs); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		_ = os.Chtimes(f.Name(), mod, mod)
	}
	write([]PostcodeRecord{{"M11AE", 53.48, -2.23}}, time.Now())
	h := New(Config{LocalDir: dir}, quietLog())
	mux := newTestMux(h)
	if rec := get(t, mux, "/api/v1/maps/postcode?q=M11AE"); rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	write([]PostcodeRecord{{"M11AE", 53.48, -2.23}, {"M11AF", 53.47, -2.24}}, time.Now().Add(time.Second))
	if _, err := h.pcs.reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rec := get(t, mux, "/api/v1/maps/postcode?q=M11AF"); rec.Code != http.StatusOK {
		t.Fatalf("new postcode after reload: %d", rec.Code)
	}
}

// Opt-in: MAPS_TEST_DIR=<dir with uk.pmtiles and postcodes-gb.bin> runs
// against the real files.
func TestRealMapFiles(t *testing.T) {
	dir := os.Getenv("MAPS_TEST_DIR")
	if dir == "" {
		t.Skip("MAPS_TEST_DIR not set")
	}
	mux := newTestMux(New(Config{LocalDir: dir}, quietLog()))
	for _, c := range []struct {
		url    string
		status int
		size   int // expected body size, 0 = any
	}{
		{"/api/v1/maps/tiles.json", 200, 0},
		{"/api/v1/maps/tiles/0/0/0.mvt", 200, 66795},
		{"/api/v1/maps/tiles/14/8185/5448.mvt", 200, 70344}, // central London, via leaf directories
		{"/api/v1/maps/tiles/10/0/0.mvt", 204, 0},           // outside the UK
		{"/api/v1/maps/postcode?q=SW1A1AA", 200, 0},
		{"/api/v1/maps/postcode?q=ZE1+0AA", 200, 0},
	} {
		rec := get(t, mux, c.url)
		if rec.Code != c.status || (c.size != 0 && rec.Body.Len() != c.size) {
			t.Errorf("%s: %d, %d bytes; want %d, %d bytes", c.url, rec.Code, rec.Body.Len(), c.status, c.size)
			continue
		}
		t.Logf("%s: %d, %d bytes %s", c.url, rec.Code, rec.Body.Len(), rec.Header().Get("Content-Encoding"))
	}
}
