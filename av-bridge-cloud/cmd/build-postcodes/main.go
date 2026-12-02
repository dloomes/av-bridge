// Command build-postcodes turns OS Code-Point Open (CSV, GB) into the compact
// postcode index the cloud's /api/v1/maps/postcode endpoint serves.
//
//	build-postcodes -in <unzipped codepo_gb dir> -out postcodes-gb.bin
//
// Every *.csv under -in is read (Code-Point Open has one per postcode area,
// no header row). Columns used: 0 postcode, 1 positional quality, 2 eastings,
// 3 northings. Rows with quality 90 (no coordinates) are skipped. Eastings and
// northings (OSGB36 National Grid) are converted to WGS84.
//
// Code-Point Open: Contains OS data © Crown copyright and database right,
// Open Government Licence v3.0. It covers Great Britain only; Northern
// Ireland (BT) postcodes are not in it.
package main

import (
	"bufio"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dloomes/av-bridge-cloud/internal/maps"
)

func main() {
	in := flag.String("in", "", "directory containing the Code-Point Open CSV files (searched recursively)")
	out := flag.String("out", "postcodes-gb.bin", "index file to write")
	flag.Parse()
	if *in == "" {
		fmt.Fprintln(os.Stderr, "usage: build-postcodes -in <dir> [-out postcodes-gb.bin]")
		os.Exit(2)
	}
	if err := run(*in, *out); err != nil {
		fmt.Fprintln(os.Stderr, "build-postcodes:", err)
		os.Exit(1)
	}
}

type stats struct {
	files, rows, noCoords, invalid int
}

func run(in, out string) error {
	var recs []maps.PostcodeRecord
	var st stats
	err := filepath.WalkDir(in, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.EqualFold(filepath.Ext(path), ".csv") {
			return nil
		}
		// Doc/ holds a column-headers CSV, not data.
		if strings.Contains(strings.ToLower(filepath.Base(path)), "header") {
			return nil
		}
		f, err := os.Open(path) // #nosec G304 G122 -- offline build tool reading the operator's own input directory; no untrusted party can swap files mid-walk
		if err != nil {
			return err
		}
		defer f.Close()
		st.files++
		return readCSV(f, &recs, &st)
	})
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return errors.New("no postcodes found - is -in the unzipped Code-Point Open directory?")
	}
	tmp := out + ".tmp"
	f, err := os.Create(tmp) // #nosec G304 -- operator-supplied output path
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	n, err := maps.WriteIndex(w, recs)
	if err == nil {
		err = w.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, out); err != nil {
		return err
	}
	info, err := os.Stat(out)
	if err != nil {
		return err
	}
	fmt.Printf("files=%d rows=%d written=%d skipped_no_coords=%d skipped_invalid=%d bytes=%d -> %s\n",
		st.files, st.rows, n, st.noCoords, st.invalid, info.Size(), out)
	return nil
}

func readCSV(r io.Reader, recs *[]maps.PostcodeRecord, st *stats) error {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	for {
		row, err := cr.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		st.rows++
		if len(row) < 4 {
			st.invalid++
			continue
		}
		pc, err := maps.NormalisePostcode(row[0])
		if err != nil {
			st.invalid++
			continue
		}
		quality := strings.TrimSpace(row[1])
		e, err1 := strconv.ParseFloat(strings.TrimSpace(row[2]), 64)
		n, err2 := strconv.ParseFloat(strings.TrimSpace(row[3]), 64)
		if err1 != nil || err2 != nil {
			st.invalid++
			continue
		}
		if quality == "90" || (e == 0 && n == 0) {
			st.noCoords++
			continue
		}
		lat, lon := maps.GridToWGS84(e, n)
		*recs = append(*recs, maps.PostcodeRecord{Postcode: pc, Lat: lat, Lon: lon})
	}
}
