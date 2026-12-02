package maps

import (
	"bytes"
	"math"
	"testing"
)

func TestNormalisePostcode(t *testing.T) {
	good := map[string]string{
		"SW1A1AA":     "SW1A1AA",
		"sw1a 1aa":    "SW1A1AA",
		" SW1A  1AA ": "SW1A1AA",
		"b1  1aa":     "B11AA",
		"M1 1AE":      "M11AE",
		"cr2 6xh":     "CR26XH",
		"DN55 1PT":    "DN551PT",
		"EC1A 1BB":    "EC1A1BB",
		"bt1 1aa":     "BT11AA",
		"W1A\t0AX":    "W1A0AX",
	}
	for in, want := range good {
		got, err := NormalisePostcode(in)
		if err != nil || got != want {
			t.Errorf("NormalisePostcode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "SW1A", "1AA", "SW1A 1A", "SW1A 1AAA", "SW1A-1AA", "12345", "ABCDEFG"} {
		if got, err := NormalisePostcode(in); err == nil {
			t.Errorf("NormalisePostcode(%q) = %q, want error", in, got)
		}
	}
}

func TestFormatPostcode(t *testing.T) {
	for in, want := range map[string]string{"SW1A1AA": "SW1A 1AA", "B11AA": "B1 1AA", "M11AE": "M1 1AE"} {
		if got := FormatPostcode(in); got != want {
			t.Errorf("FormatPostcode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsNorthernIreland(t *testing.T) {
	if !IsNorthernIreland("BT11AA") || IsNorthernIreland("B11AA") {
		t.Fatal("BT detection wrong")
	}
}

func TestIndexRoundTrip(t *testing.T) {
	recs := []PostcodeRecord{
		{"SW1A1AA", 51.501009, -0.141588},
		{"B11AA", 52.479, -1.903},
		{"ZE10AA", 60.155, -1.146},
		{"AB101AA", 57.148, -2.096},
		{"B11AA", 0, 0}, // duplicate: first wins
	}
	var buf bytes.Buffer
	n, err := WriteIndex(&buf, recs)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Fatalf("wrote %d, want 4", n)
	}
	if buf.Len() != indexHeader+4*recordLen {
		t.Fatalf("size %d", buf.Len())
	}
	idx, err := ParseIndex(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if idx.Len() != 4 {
		t.Fatalf("Len = %d", idx.Len())
	}
	for _, want := range []PostcodeRecord{
		{"SW1A1AA", 51.501009, -0.141588},
		{"B11AA", 52.479, -1.903},
		{"ZE10AA", 60.155, -1.146},
		{"AB101AA", 57.148, -2.096},
	} {
		lat, lon, ok := idx.Lookup(want.Postcode)
		if !ok {
			t.Errorf("%s not found", want.Postcode)
			continue
		}
		if math.Abs(lat-want.Lat) > 1e-6 || math.Abs(lon-want.Lon) > 1e-6 {
			t.Errorf("%s = %f,%f; want %f,%f", want.Postcode, lat, lon, want.Lat, want.Lon)
		}
	}
	for _, miss := range []string{"SW1A1AB", "A", "B11A", "ZZ999ZZ", "", "TOOLONGX"} {
		if _, _, ok := idx.Lookup(miss); ok {
			t.Errorf("%q unexpectedly found", miss)
		}
	}
}

func TestParseIndexRejectsBadFiles(t *testing.T) {
	var buf bytes.Buffer
	if _, err := WriteIndex(&buf, []PostcodeRecord{{"B11AA", 1, 1}, {"B11AB", 1, 1}}); err != nil {
		t.Fatal(err)
	}
	good := buf.Bytes()
	if _, err := ParseIndex(good[:len(good)-1]); err == nil {
		t.Error("truncated file accepted")
	}
	bad := append([]byte(nil), good...)
	bad[0] = 'X'
	if _, err := ParseIndex(bad); err == nil {
		t.Error("bad magic accepted")
	}
	// Swap the two keys: unsorted.
	unsorted := append([]byte(nil), good...)
	copy(unsorted[indexHeader:], "B11AB\x00\x00")
	copy(unsorted[indexHeader+recordLen:], "B11AA\x00\x00")
	if _, err := ParseIndex(unsorted); err == nil {
		t.Error("unsorted file accepted")
	}
}
