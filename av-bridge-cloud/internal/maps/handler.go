// Package maps serves the portal's base map and postcode lookup from our own
// storage, so no map or address data goes to a third-party map service.
//
//   - Vector tiles come from one PMTiles archive (a UK extract of the
//     Protomaps OpenStreetMap basemap), read with ranged GETs by the small
//     PMTiles v3 reader in pmtiles.go; directories are kept in a bounded LRU.
//   - Postcodes come from a compact index built from OS Code-Point Open by
//     cmd/build-postcodes, loaded whole into memory.
//
// Both files live in a private S3 bucket (MAPS_BUCKET); MAPS_LOCAL_DIR points
// at a local directory instead, for development. Each is re-checked every
// few minutes and reloaded when its ETag changes, so uploading a new file
// needs no restart.
package maps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Config is where the map assets live. Bucket wins over LocalDir.
type Config struct {
	Bucket       string // MAPS_BUCKET
	LocalDir     string // MAPS_LOCAL_DIR (dev only)
	TilesKey     string // MAPS_TILES_KEY, default uk.pmtiles
	PostcodesKey string // MAPS_POSTCODES_KEY, default postcodes-gb.bin
}

// Attribution is shown on the map (the portal renders its own, linked copy).
const Attribution = "© OpenStreetMap contributors · Protomaps"

const (
	// immutable is the cache policy for a tile requested at the current
	// archive version: its bytes can never change at that URL.
	immutable = "private, max-age=31536000, immutable"
	shortLive = "private, max-age=300"

	postcodeTTL     = 10 * time.Minute // re-check the index's ETag this often
	postcodeRetry   = time.Minute      // after a failed load
	postcodeTimeout = 2 * time.Minute  // one whole-index download
)

type postcodeState struct {
	idx  *PostcodeIndex
	etag string
}

// Handler serves the /api/v1/maps routes.
type Handler struct {
	cfg   Config
	log   *slog.Logger
	tiles *archive // nil: tiles off
	pcs   *refresher[*postcodeState]
}

// New builds the handler. It never fails: with no storage configured the
// tile routes answer 404 and the postcode route 503, which the portal shows
// as "not set up".
func New(cfg Config, log *slog.Logger) *Handler {
	if cfg.TilesKey == "" {
		cfg.TilesKey = "uk.pmtiles"
	}
	if cfg.PostcodesKey == "" {
		cfg.PostcodesKey = "postcodes-gb.bin"
	}
	h := &Handler{cfg: cfg, log: log}
	var src objectSource
	switch {
	case cfg.Bucket != "":
		s, err := newS3Source(context.Background(), cfg.Bucket)
		if err != nil {
			log.Error("maps: S3 client failed; maps disabled", "bucket", cfg.Bucket, "err", err)
			return h
		}
		src = s
		log.Info("maps enabled", "bucket", cfg.Bucket, "tiles", cfg.TilesKey, "postcodes", cfg.PostcodesKey)
	case cfg.LocalDir != "":
		src = localSource{dir: cfg.LocalDir}
		log.Warn("maps reading local files (MAPS_LOCAL_DIR) - development only", "dir", cfg.LocalDir)
	default:
		log.Info("maps disabled (MAPS_BUCKET unset)")
		return h
	}
	return h.withSource(src)
}

func (h *Handler) withSource(src objectSource) *Handler {
	h.tiles = newArchive(src, h.cfg.TilesKey)
	key := h.cfg.PostcodesKey
	h.pcs = newRefresher(postcodeTTL, postcodeRetry, postcodeTimeout,
		func(ctx context.Context, prev *postcodeState) (*postcodeState, error) {
			etag := ""
			if prev != nil {
				etag = prev.etag
			}
			start := time.Now()
			b, newTag, err := src.readAll(ctx, key, etag)
			if errors.Is(err, errNotModified) {
				return prev, nil
			}
			if err == nil {
				var idx *PostcodeIndex
				if idx, err = ParseIndex(b); err == nil {
					h.log.Info("maps: postcode index loaded", "postcodes", idx.Len(), "bytes", len(b), "ms", time.Since(start).Milliseconds())
					return &postcodeState{idx: idx, etag: newTag}, nil
				}
			}
			h.log.Warn("maps: postcode index load failed", "key", key, "err", err)
			return nil, err
		})
	// Warm both so the first user doesn't wait.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), postcodeTimeout)
		defer cancel()
		_, _ = h.tiles.hdr.get(ctx)
		_, _ = h.pcs.get(ctx)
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

// tilesError answers a failure to read the archive: missing archive = not
// set up (404); anything else is a storage problem (503).
func (h *Handler) tilesError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errNotFound):
		writeErr(w, http.StatusNotFound, "not_configured", notSetUp)
	case errors.Is(err, context.Canceled) && r.Context().Err() != nil:
		// Client went away.
	default:
		h.log.Warn("maps: tile archive read failed", "key", h.cfg.TilesKey, "err", err)
		writeErr(w, http.StatusServiceUnavailable, "tiles_unavailable", "Map tiles are unavailable right now.")
	}
}

// TileJSON is GET /api/v1/maps/tiles.json: what the portal needs to build
// the map's vector source. The tile URL carries the archive version so
// tiles can be cached as immutable.
func (h *Handler) TileJSON(w http.ResponseWriter, r *http.Request) {
	if h.tiles == nil {
		writeErr(w, http.StatusNotFound, "not_configured", notSetUp)
		return
	}
	st, err := h.tiles.hdr.get(r.Context())
	if err != nil {
		h.tilesError(w, r, err)
		return
	}
	hd := st.h
	writeJSON(w, http.StatusOK, shortLive, map[string]any{
		"tilejson":    "3.0.0",
		"version":     st.version,
		"tiles":       []string{"/api/v1/maps/tiles/{z}/{x}/{y}.mvt?v=" + st.version},
		"minzoom":     hd.MinZoom,
		"maxzoom":     hd.MaxZoom,
		"bounds":      []float64{e7(hd.MinLonE7), e7(hd.MinLatE7), e7(hd.MaxLonE7), e7(hd.MaxLatE7)},
		"center":      []float64{e7(hd.CenterLonE7), e7(hd.CenterLatE7), float64(hd.CenterZoom)},
		"attribution": Attribution,
	})
}

func e7(v int32) float64 { return float64(v) / 1e7 }

// Tile is GET /api/v1/maps/tiles/{z}/{x}/{file} where file is "{y}.mvt".
func (h *Handler) Tile(w http.ResponseWriter, r *http.Request) {
	if h.tiles == nil {
		writeErr(w, http.StatusNotFound, "not_configured", notSetUp)
		return
	}
	z, x, y, ok := parseTile(r.PathValue("z"), r.PathValue("x"), r.PathValue("file"))
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad_tile", "Tile address must be /{z}/{x}/{y}.mvt.")
		return
	}
	data, st, err := h.tiles.tile(r.Context(), z, x, y)
	if errors.Is(err, errOutOfRange) {
		writeErr(w, http.StatusNotFound, "not_found", "No such tile.")
		return
	}
	if err != nil {
		h.tilesError(w, r, err)
		return
	}
	if st.h.TileType != tileTypeMVT {
		writeErr(w, http.StatusNotFound, "not_found", "The archive doesn't hold vector tiles.")
		return
	}
	cache := shortLive
	if r.URL.Query().Get("v") == st.version {
		cache = immutable
	}
	w.Header().Set("Cache-Control", cache)
	if data == nil {
		// No tile at this address (sea, or outside the extract): an empty
		// tile to MapLibre.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Serve plain MVT. Passing the archive's gzip through with a
	// Content-Encoding header broke the map in UAT: the portal's proxy
	// (Next.js rewrites on Amplify) decodes gzip but can keep the header, so
	// the browser got undecodable bytes. Decoding here works behind any proxy.
	plain, err := decompress(data, st.h.TileCompression, maxTileDecoded)
	if err != nil {
		h.tilesError(w, r, err)
		return
	}
	data = plain
	w.Header().Set("Content-Type", "application/x-protobuf")
	// Tile bytes are fixed for an archive version and address.
	w.Header().Set("ETag", `"`+st.version+"-"+strconv.FormatUint(zxyToID(z, x, y), 36)+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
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

// Postcode is GET /api/v1/maps/postcode?q=SW1A1AA.
func (h *Handler) Postcode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	compact, err := NormalisePostcode(q)
	if err != nil {
		if IsOutwardCode(q) {
			writeErr(w, http.StatusBadRequest, "incomplete_postcode", "Enter the full postcode, for example SW1A 1AA.")
			return
		}
		writeErr(w, http.StatusBadRequest, "invalid_postcode", "That isn't a valid UK postcode.")
		return
	}
	if IsNorthernIreland(compact) {
		writeErr(w, http.StatusNotFound, "northern_ireland", "Northern Ireland postcodes aren't included - enter coordinates manually.")
		return
	}
	if h.pcs == nil {
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "Postcode lookup isn't available on this server - enter coordinates manually.")
		return
	}
	st, err := h.pcs.get(r.Context())
	if err != nil {
		if r.Context().Err() != nil {
			return // client went away
		}
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "Postcode lookup isn't available on this server - enter coordinates manually.")
		return
	}
	lat, lon, ok := st.idx.Lookup(compact)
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
