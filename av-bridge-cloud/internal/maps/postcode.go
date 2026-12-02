package maps

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
)

// Postcode index: a compact, sorted binary file built from OS Code-Point
// Open by cmd/build-postcodes and loaded whole into memory by the server.
//
// Layout (little-endian):
//
//	magic   [8]byte  "MPCIDX01"
//	count   uint32
//	records count × 15 bytes, sorted by key:
//	  key [7]byte  postcode, upper case, no spaces, NUL-padded on the right
//	  lat int32    microdegrees (WGS84)
//	  lon int32    microdegrees (WGS84)
//
// About 1.7 million GB postcodes → ~26 MB.

const (
	indexMagic   = "MPCIDX01"
	indexHeader  = len(indexMagic) + 4
	keyLen       = 7
	recordLen    = keyLen + 8
	microDegrees = 1e6
)

// postcodeRe matches a compact (spaceless, upper-case) UK postcode: outward
// code of 2-4 characters then an inward code of a digit and two letters.
var postcodeRe = regexp.MustCompile(`^[A-Z]{1,2}[0-9][0-9A-Z]?[0-9][A-Z]{2}$`)

// outwardRe matches an outward code on its own ("SW1A", "M1").
var outwardRe = regexp.MustCompile(`^[A-Z]{1,2}[0-9][0-9A-Z]?$`)

// ErrInvalidPostcode is returned for input that can't be a UK postcode.
var ErrInvalidPostcode = errors.New("not a valid UK postcode")

// compactPostcode upper-cases q and strips all whitespace (including
// no-break spaces).
func compactPostcode(q string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(q) {
		switch r {
		case ' ', '\t', '\n', '\r', ' ':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// IsOutwardCode reports whether q is only the first half of a postcode
// ("SW1A"), so the user can be asked for the whole thing.
func IsOutwardCode(q string) bool {
	return outwardRe.MatchString(compactPostcode(q))
}

// NormalisePostcode upper-cases q and strips all whitespace, returning the
// compact form ("SW1A1AA"). It fails when the result isn't postcode-shaped.
func NormalisePostcode(q string) (string, error) {
	s := compactPostcode(q)
	if !postcodeRe.MatchString(s) {
		return "", ErrInvalidPostcode
	}
	return s, nil
}

// FormatPostcode turns a compact postcode into its display form with a
// single space before the inward code ("SW1A1AA" → "SW1A 1AA").
func FormatPostcode(compact string) string {
	if len(compact) < 5 {
		return compact
	}
	return compact[:len(compact)-3] + " " + compact[len(compact)-3:]
}

// IsNorthernIreland reports whether a compact postcode is in the BT area,
// which Code-Point Open doesn't cover.
func IsNorthernIreland(compact string) bool {
	return strings.HasPrefix(compact, "BT")
}

// PostcodeRecord is one postcode and its WGS84 position.
type PostcodeRecord struct {
	Postcode string // compact form
	Lat, Lon float64
}

// WriteIndex sorts records by postcode, drops duplicates (first one wins)
// and writes the binary index to w. It returns the number written.
func WriteIndex(w io.Writer, records []PostcodeRecord) (int, error) {
	sort.SliceStable(records, func(i, j int) bool { return records[i].Postcode < records[j].Postcode })
	out := make([]PostcodeRecord, 0, len(records))
	for i, r := range records {
		if len(r.Postcode) == 0 || len(r.Postcode) > keyLen {
			return 0, fmt.Errorf("postcode %q: length must be 1-%d", r.Postcode, keyLen)
		}
		if i > 0 && r.Postcode == records[i-1].Postcode {
			continue
		}
		out = append(out, r)
	}
	if len(out) > math.MaxUint32 {
		return 0, errors.New("too many postcodes")
	}
	buf := make([]byte, indexHeader+recordLen*len(out))
	copy(buf, indexMagic)
	binary.LittleEndian.PutUint32(buf[len(indexMagic):], uint32(len(out))) // #nosec G115 -- bounded above
	for i, r := range out {
		rec := buf[indexHeader+i*recordLen:]
		copy(rec[:keyLen], r.Postcode)
		binary.LittleEndian.PutUint32(rec[keyLen:], uint32(toMicro(r.Lat)))   // #nosec G115 -- two's-complement round trip
		binary.LittleEndian.PutUint32(rec[keyLen+4:], uint32(toMicro(r.Lon))) // #nosec G115 -- two's-complement round trip
	}
	_, err := w.Write(buf)
	return len(out), err
}

func toMicro(deg float64) int32 {
	return int32(math.Round(deg * microDegrees))
}

// PostcodeIndex is a loaded index. Lookups are a binary search over the
// raw bytes; nothing is unpacked up front.
type PostcodeIndex struct {
	data  []byte // records only
	count int
}

// ParseIndex validates b as an index file and wraps it (without copying).
func ParseIndex(b []byte) (*PostcodeIndex, error) {
	if len(b) < indexHeader || string(b[:len(indexMagic)]) != indexMagic {
		return nil, errors.New("postcode index: bad magic")
	}
	count := int(binary.LittleEndian.Uint32(b[len(indexMagic):]))
	if len(b) != indexHeader+count*recordLen {
		return nil, fmt.Errorf("postcode index: size %d does not match %d records", len(b), count)
	}
	idx := &PostcodeIndex{data: b[indexHeader:], count: count}
	for i := 1; i < count; i++ {
		if bytes.Compare(idx.key(i-1), idx.key(i)) >= 0 {
			return nil, fmt.Errorf("postcode index: not sorted at record %d", i)
		}
	}
	return idx, nil
}

// Len is the number of postcodes in the index.
func (p *PostcodeIndex) Len() int { return p.count }

func (p *PostcodeIndex) key(i int) []byte {
	return p.data[i*recordLen : i*recordLen+keyLen]
}

// Lookup finds a compact postcode. ok is false when it isn't in the index.
func (p *PostcodeIndex) Lookup(compact string) (lat, lon float64, ok bool) {
	if len(compact) == 0 || len(compact) > keyLen {
		return 0, 0, false
	}
	var want [keyLen]byte
	copy(want[:], compact)
	i := sort.Search(p.count, func(i int) bool { return bytes.Compare(p.key(i), want[:]) >= 0 })
	if i >= p.count || !bytes.Equal(p.key(i), want[:]) {
		return 0, 0, false
	}
	rec := p.data[i*recordLen:]
	la := int32(binary.LittleEndian.Uint32(rec[keyLen:]))   // #nosec G115 -- two's-complement round trip
	lo := int32(binary.LittleEndian.Uint32(rec[keyLen+4:])) // #nosec G115 -- two's-complement round trip
	return float64(la) / microDegrees, float64(lo) / microDegrees, true
}
