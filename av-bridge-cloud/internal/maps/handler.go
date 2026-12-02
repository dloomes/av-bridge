// Package maps serves the portal's base map and postcode lookup from our own
// storage, so no map or address data goes to a third-party map service.
//
//   - Vector tiles come from one PMTiles archive (a UK extract of the
//     Protomaps OpenStreetMap basemap) read with HTTP range requests via
//     go-pmtiles, which caches the archive's directories in memory.
//   - Postcodes come from a compact index built from OS Code-Point Open by
//     cmd/build-postcodes, loaded whole into memory on first use.
//
// Both files live in a private S3 bucket (MAPS_BUCKET). MAPS_LOCAL_DIR points
// at a local directory instead, for development.
package maps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/protomaps/go-pmtiles/pmtiles"
	"gocloud.dev/blob"
	_ "gocloud.dev/blob/s3blob" // registers s3:// bucket URLs
)

// Config is where the map assets live. Bucket wins over LocalDir.
type Config struct {
	Bucket       string // MAPS_BUCKET
	LocalDir     string // MAPS_LOCAL_DIR (dev only)
	TilesKey     string // MAPS_TILES_KEY, default uk.pmtiles
	PostcodesKey string // MAPS_POSTCODES_KEY, default postcodes-gb.bin
}

// Attribution is shown on the map; the portal renders it too.
const Attribution = "© OpenStreetMap contributors · Protomaps"

const (
	// tileCacheMB bounds go-pmtiles' directory cache.
	tileCacheMB = 64
	// headerTTL is how long a read of the archive header (and so its
	// version) is trusted before checking for a replaced archive.
	headerTTL = 5 * time.Minute
	// postcodeRetry spaces out reload attempts after a failed load.
	postcodeRetry = time.Minute
	// immutable is the cache policy for a tile requested at the current
	// archive version: its bytes can never change at that URL.
	immutable = "private, max-age=31536000, immutable"
	shortLive = "private, max-age=300"
)

// store is the minimum the handler needs from S3 or a local directory.
type store interface {
	tiles() pmtiles.Bucket
	readAll(ctx context.Context, key string) ([]byte, error)
}

type s3Store struct{ b *blob.Bucket }

func (s s3Store) tiles() pmtiles.Bucket { return pmtiles.BucketAdapter{Bucket: s.b} }
func (s s3Store) readAll(ctx context.Context, key string) ([]byte, error) {
	return s.b.ReadAll(ctx, key)
}

type localStore struct{ dir string }

func (s localStore) tiles() pmtiles.Bucket { return pmtiles.NewFileBucket(s.dir) }
func (s localStore) readAll(_ context.Context, key string) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.dir, filepath.FromSlash(key))) // #nosec G304 -- key comes from server config, not the request
}

// Handler serves the /api/v1/maps routes.
type Handler struct {
	cfg     Config
	log     *slog.Logger
	store   store
	archive string // TilesKey without ".pmtiles" (go-pmtiles appends it)
	server  *pmtiles.Server

	hdrMu   sync.Mutex
	hdr     pmtiles.HeaderV3
	version string
	hdrAt   time.Time

	pcMu      sync.Mutex
	pc        *PostcodeIndex
	pcFailed  time.Time
	pcLastErr error
}

// New builds the handler. It never fails: with no storage configured (or one
// that can't be opened) the tile routes answer 404 and the postcode route
// 503, which the portal shows as "not set up".
func New(cfg Config, log *slog.Logger) *Handler {
	if cfg.TilesKey == "" {
		cfg.TilesKey = "uk.pmtiles"
	}
	if cfg.PostcodesKey == "" {
		cfg.PostcodesKey = "postcodes-gb.bin"
	}
	h := &Handler{cfg: cfg, log: log}
	switch {
	case cfg.Bucket != "":
		b, err := blob.OpenBucket(context.Background(), "s3://"+cfg.Bucket)
		if err != nil {
			log.Error("maps: open bucket failed; maps disabled", "bucket", cfg.Bucket, "err", err)
			return h
		}
		h.store = s3Store{b: b}
		log.Info("maps enabled", "bucket", cfg.Bucket, "tiles", cfg.TilesKey, "postcodes", cfg.PostcodesKey)
	case cfg.LocalDir != "":
		h.store = localStore{dir: cfg.LocalDir}
		log.Warn("maps reading local files (MAPS_LOCAL_DIR) - development only", "dir", cfg.LocalDir)
	default:
		log.Info("maps disabled (MAPS_BUCKET unset)")
		return h
	}
	if !strings.HasSuffix(cfg.TilesKey, ".pmtiles") {
		log.Error("maps: MAPS_TILES_KEY must end in .pmtiles; tiles disabled", "key", cfg.TilesKey)
	} else {
		h.archive = strings.TrimSuffix(cfg.TilesKey, ".pmtiles")
		// go-pmtiles logs every directory fetch; keep that at debug.
		srv, err := pmtiles.NewServerWithBucket(h.store.tiles(), "", slog.NewLogLogger(log.Handler(), slog.LevelDebug), tileCacheMB, "")
		if err != nil {
			log.Error("maps: tile server failed; tiles disabled", "err", err)
		} else {
			srv.Start()
			h.server = srv
		}
	}
	// Warm the postcode index so the first lookup doesn't wait for it.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, _ = h.postcodes(ctx)
	}()
	return h
}

func writeJSON(w http.ResponseWriter, status int, cache string, v any) {
	w.Header().Set("Content-Type", "application/json")
	if cache != "" {
		w.Header().Set("Cache-Control", cache)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, "no-store", map[string]string{"error": code, "message": msg})
}

const notSetUp = "The map isn't set up on this server."

// header returns the archive header and a short version string derived
// from the archive's ETag, re-reading it at most every headerTTL.
func (h *Handler) header(ctx context.Context) (pmtiles.HeaderV3, string, error) {
	h.hdrMu.Lock()
	defer h.hdrMu.Unlock()
	if h.version != "" && time.Since(h.hdrAt) < headerTTL {
		return h.hdr, h.version, nil
	}
	r, etag, _, err := h.store.tiles().NewRangeReaderEtag(ctx, h.cfg.TilesKey, 0, pmtiles.HeaderV3LenBytes, "")
	if err != nil {
		return pmtiles.HeaderV3{}, "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return pmtiles.HeaderV3{}, "", err
	}
	hdr, err := pmtiles.DeserializeHeader(b)
	if err != nil {
		return pmtiles.HeaderV3{}, "", err
	}
	sum := sha256.Sum256([]byte(etag))
	h.hdr, h.version, h.hdrAt = hdr, hex.EncodeToString(sum[:])[:16], time.Now()
	return h.hdr, h.version, nil
}

// TileJSON is GET /api/v1/maps/tiles.json: what the portal needs to build
// the map's vector source. The tile URL carries the archive version so
// tiles can be cached as immutable.
func (h *Handler) TileJSON(w http.ResponseWriter, r *http.Request) {
	if h.server == nil {
		writeErr(w, http.StatusNotFound, "not_configured", notSetUp)
		return
	}
	hdr, version, err := h.header(r.Context())
	if err != nil {
		h.log.Warn("maps: read tile archive header failed", "key", h.cfg.TilesKey, "err", err)
		writeErr(w, http.StatusNotFound, "not_configured", notSetUp)
		return
	}
	writeJSON(w, http.StatusOK, shortLive, map[string]any{
		"tilejson":    "3.0.0",
		"version":     version,
		"tiles":       []string{"/api/v1/maps/tiles/{z}/{x}/{y}.mvt?v=" + version},
		"minzoom":     hdr.MinZoom,
		"maxzoom":     hdr.MaxZoom,
		"bounds":      []float64{e7(hdr.MinLonE7), e7(hdr.MinLatE7), e7(hdr.MaxLonE7), e7(hdr.MaxLatE7)},
		"center":      []float64{e7(hdr.CenterLonE7), e7(hdr.CenterLatE7), float64(hdr.CenterZoom)},
		"attribution": Attribution,
	})
}

func e7(v int32) float64 { return float64(v) / 1e7 }

// Tile is GET /api/v1/maps/tiles/{z}/{x}/{file} where file is "{y}.mvt".
func (h *Handler) Tile(w http.ResponseWriter, r *http.Request) {
	if h.server == nil {
		writeErr(w, http.StatusNotFound, "not_configured", notSetUp)
		return
	}
	z, x, y, ok := parseTile(r.PathValue("z"), r.PathValue("x"), r.PathValue("file"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad_tile", "Tile address must be /{z}/{x}/{y}.mvt.")
		return
	}
	cache := shortLive
	if v := r.URL.Query().Get("v"); v != "" {
		if _, current, err := h.header(r.Context()); err == nil && v == current {
			cache = immutable
		}
	}
	status, headers, body := h.server.Get(r.Context(), fmt.Sprintf("/%s/%d/%d/%d.mvt", h.archive, z, x, y))
	switch status {
	case http.StatusOK:
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Cache-Control", cache)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	case http.StatusNoContent:
		// No tile at this address (sea, or outside the extract): an empty
		// tile to MapLibre.
		w.Header().Set("Cache-Control", cache)
		w.WriteHeader(http.StatusNoContent)
	case 499:
		// Client went away.
	default:
		if status >= 500 {
			h.log.Warn("maps: tile read failed", "status", status, "body", string(body))
			writeErr(w, http.StatusBadGateway, "tiles_unavailable", "Map tiles are unavailable right now.")
			return
		}
		writeErr(w, http.StatusNotFound, "not_found", "No such tile.")
	}
}

func parseTile(zs, xs, file string) (z uint8, x, y uint32, ok bool) {
	ys, found := strings.CutSuffix(file, ".mvt")
	if !found {
		return 0, 0, 0, false
	}
	zz, err1 := strconv.ParseUint(zs, 10, 8)
	xx, err2 := strconv.ParseUint(xs, 10, 32)
	yy, err3 := strconv.ParseUint(ys, 10, 32)
	if err1 != nil || err2 != nil || err3 != nil || zz > 30 {
		return 0, 0, 0, false
	}
	if xx >= 1<<zz || yy >= 1<<zz {
		return 0, 0, 0, false
	}
	return uint8(zz), uint32(xx), uint32(yy), true // #nosec G115 -- bounded by ParseUint bit sizes
}

var errPostcodesOff = errors.New("postcode lookup is not configured")

// postcodes returns the loaded index, loading it on first use. A failed
// load is retried at most once a minute.
func (h *Handler) postcodes(ctx context.Context) (*PostcodeIndex, error) {
	if h.store == nil {
		return nil, errPostcodesOff
	}
	h.pcMu.Lock()
	defer h.pcMu.Unlock()
	if h.pc != nil {
		return h.pc, nil
	}
	if !h.pcFailed.IsZero() && time.Since(h.pcFailed) < postcodeRetry {
		return nil, h.pcLastErr
	}
	start := time.Now()
	b, err := h.store.readAll(ctx, h.cfg.PostcodesKey)
	if err == nil {
		h.pc, err = ParseIndex(b)
	}
	if err != nil {
		h.pcFailed, h.pcLastErr = time.Now(), err
		h.log.Warn("maps: postcode index load failed", "key", h.cfg.PostcodesKey, "err", err)
		return nil, err
	}
	h.log.Info("maps: postcode index loaded", "postcodes", h.pc.Len(), "bytes", len(b), "ms", time.Since(start).Milliseconds())
	return h.pc, nil
}

// Postcode is GET /api/v1/maps/postcode?q=SW1A1AA.
func (h *Handler) Postcode(w http.ResponseWriter, r *http.Request) {
	compact, err := NormalisePostcode(r.URL.Query().Get("q"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_postcode", "That isn't a valid UK postcode.")
		return
	}
	if IsNorthernIreland(compact) {
		writeErr(w, http.StatusNotFound, "northern_ireland", "Northern Ireland postcodes aren't included - enter coordinates manually.")
		return
	}
	idx, err := h.postcodes(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "Postcode lookup isn't available on this server - enter coordinates manually.")
		return
	}
	lat, lon, ok := idx.Lookup(compact)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "Postcode "+FormatPostcode(compact)+" wasn't found.")
		return
	}
	writeJSON(w, http.StatusOK, "private, max-age=86400", map[string]any{
		"postcode": FormatPostcode(compact),
		"lat":      lat,
		"lon":      lon,
	})
}
