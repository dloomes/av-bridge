package maps

import (
	"math"
	"testing"
)

func dms(d, m, s float64) float64 { return d + m/60 + s/3600 }

// OS worked example ("A guide to coordinate systems in Great Britain",
// annex C): grid 651409.903, 313177.270 is OSGB36 52°39′27.2531″N,
// 1°43′04.5177″E.
func TestGridToOSGB36_OSWorkedExample(t *testing.T) {
	lat, lon := GridToOSGB36(651409.903, 313177.270)
	wantLat, wantLon := dms(52, 39, 27.2531), dms(1, 43, 4.5177)
	// 0.0001″ ≈ 3 mm.
	if d := math.Abs(lat - wantLat); d > 0.0001/3600 {
		t.Errorf("lat = %.8f, want %.8f (off %.6f″)", lat, wantLat, d*3600)
	}
	if d := math.Abs(lon - wantLon); d > 0.0001/3600 {
		t.Errorf("lon = %.8f, want %.8f (off %.6f″)", lon, wantLon, d*3600)
	}
}

func TestGridToWGS84_KnownPoints(t *testing.T) {
	cases := []struct {
		name     string
		e, n     float64
		lat, lon float64
		tolM     float64
	}{
		// Same OS point after the Helmert shift (as published by Movable
		// Type's OsGridRef reference implementation): 52°39′28.72″N,
		// 1°42′57.79″E.
		{"OS worked example", 651409.903, 313177.270, dms(52, 39, 28.72), dms(1, 42, 57.79), 1},
		// SW1A 1AA (Buckingham Palace) in Code-Point Open: 529090, 179645,
		// published elsewhere as 51.501009, -0.141588.
		{"SW1A 1AA", 529090, 179645, 51.501009, -0.141588, 5},
	}
	for _, c := range cases {
		lat, lon := GridToWGS84(c.e, c.n)
		dLat := (lat - c.lat) * 111_320
		dLon := (lon - c.lon) * 111_320 * math.Cos(c.lat*math.Pi/180)
		if d := math.Hypot(dLat, dLon); d > c.tolM {
			t.Errorf("%s: got %.6f, %.6f; want %.6f, %.6f (off %.1f m, tolerance %.0f m)", c.name, lat, lon, c.lat, c.lon, d, c.tolM)
		}
	}
}

// The Helmert shift alone should move a point in Great Britain by roughly
// 100-150 m — a sanity check that the sign of the parameters is right.
func TestOSGB36ToWGS84_ShiftSize(t *testing.T) {
	lat, lon := 51.5, -0.12
	wl, wn := OSGB36ToWGS84(lat, lon)
	dLat := (wl - lat) * 111_320
	dLon := (wn - lon) * 111_320 * math.Cos(lat*math.Pi/180)
	if d := math.Hypot(dLat, dLon); d < 80 || d > 200 {
		t.Fatalf("datum shift %.1f m, want ~100-150 m", d)
	}
}
