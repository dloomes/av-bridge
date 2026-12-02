package maps

import "math"

// OSGB36 / British National Grid → WGS84.
//
// Code-Point Open gives each postcode as eastings/northings on the British
// National Grid (a transverse Mercator projection of the OSGB36 datum on the
// Airy 1830 ellipsoid). The portal's map works in WGS84, so the conversion is:
//
//  1. grid → OSGB36 latitude/longitude (inverse transverse Mercator, OS
//     "A guide to coordinate systems in Great Britain", annex C);
//  2. OSGB36 → WGS84 by the OS 7-parameter Helmert transform via Earth-centred
//     cartesian coordinates.
//
// The Helmert step is good to a few metres across Great Britain (OSTN15 would
// be ~10 cm), which is far finer than a postcode centroid needs.

const (
	// Airy 1830 ellipsoid.
	airyA = 6377563.396
	airyB = 6356256.909

	// WGS84 ellipsoid.
	wgsA = 6378137.0
	wgsB = 6356752.314245

	// National Grid projection.
	ngF0   = 0.9996012717
	ngLat0 = 49 * math.Pi / 180
	ngLon0 = -2 * math.Pi / 180
	ngN0   = -100000.0
	ngE0   = 400000.0
)

// OSGB36 → WGS84 Helmert parameters (the OS's published WGS84 → OSGB36
// set, negated).
const (
	helmTx = 446.448
	helmTy = -125.157
	helmTz = 542.060
	helmS  = -20.4894e-6     // scale, ppm → unitless
	helmRx = 0.1502 / 3600.0 // arc-seconds → degrees
	helmRy = 0.2470 / 3600.0
	helmRz = 0.8421 / 3600.0
)

// GridToOSGB36 converts National Grid eastings/northings (metres) to OSGB36
// latitude/longitude in degrees.
func GridToOSGB36(e, n float64) (lat, lon float64) {
	a, b := airyA, airyB
	e2 := 1 - (b*b)/(a*a)
	nn := (a - b) / (a + b)
	n2, n3 := nn*nn, nn*nn*nn

	phi := ngLat0
	m := 0.0
	for {
		phi = (n-ngN0-m)/(a*ngF0) + phi
		ma := (1 + nn + 5.0/4*n2 + 5.0/4*n3) * (phi - ngLat0)
		mb := (3*nn + 3*n2 + 21.0/8*n3) * math.Sin(phi-ngLat0) * math.Cos(phi+ngLat0)
		mc := (15.0/8*n2 + 15.0/8*n3) * math.Sin(2*(phi-ngLat0)) * math.Cos(2*(phi+ngLat0))
		md := 35.0 / 24 * n3 * math.Sin(3*(phi-ngLat0)) * math.Cos(3*(phi+ngLat0))
		m = b * ngF0 * (ma - mb + mc - md)
		if math.Abs(n-ngN0-m) < 0.00001 { // 0.01 mm
			break
		}
	}

	sinPhi, cosPhi := math.Sin(phi), math.Cos(phi)
	nu := a * ngF0 / math.Sqrt(1-e2*sinPhi*sinPhi)
	rho := a * ngF0 * (1 - e2) / math.Pow(1-e2*sinPhi*sinPhi, 1.5)
	eta2 := nu/rho - 1

	tanPhi := math.Tan(phi)
	tan2, tan4, tan6 := tanPhi*tanPhi, math.Pow(tanPhi, 4), math.Pow(tanPhi, 6)
	secPhi := 1 / cosPhi
	nu3, nu5, nu7 := nu*nu*nu, math.Pow(nu, 5), math.Pow(nu, 7)

	vii := tanPhi / (2 * rho * nu)
	viii := tanPhi / (24 * rho * nu3) * (5 + 3*tan2 + eta2 - 9*tan2*eta2)
	ix := tanPhi / (720 * rho * nu5) * (61 + 90*tan2 + 45*tan4)
	x := secPhi / nu
	xi := secPhi / (6 * nu3) * (nu/rho + 2*tan2)
	xii := secPhi / (120 * nu5) * (5 + 28*tan2 + 24*tan4)
	xiia := secPhi / (5040 * nu7) * (61 + 662*tan2 + 1320*tan4 + 720*tan6)

	de := e - ngE0
	de2, de3, de4 := de*de, de*de*de, de*de*de*de
	de5, de6, de7 := de4*de, de4*de2, de4*de3

	phi = phi - vii*de2 + viii*de4 - ix*de6
	lambda := ngLon0 + x*de - xi*de3 + xii*de5 - xiia*de7
	return phi * 180 / math.Pi, lambda * 180 / math.Pi
}

// OSGB36ToWGS84 shifts an OSGB36 latitude/longitude (degrees, height 0 on
// Airy 1830) onto WGS84.
func OSGB36ToWGS84(lat, lon float64) (float64, float64) {
	x, y, z := toCartesian(lat, lon, airyA, airyB)

	rx := helmRx * math.Pi / 180
	ry := helmRy * math.Pi / 180
	rz := helmRz * math.Pi / 180
	s1 := 1 + helmS
	x2 := helmTx + x*s1 - y*rz + z*ry
	y2 := helmTy + x*rz + y*s1 - z*rx
	z2 := helmTz - x*ry + y*rx + z*s1

	return fromCartesian(x2, y2, z2, wgsA, wgsB)
}

// GridToWGS84 converts National Grid eastings/northings straight to WGS84
// latitude/longitude in degrees.
func GridToWGS84(e, n float64) (lat, lon float64) {
	return OSGB36ToWGS84(GridToOSGB36(e, n))
}

func toCartesian(latDeg, lonDeg, a, b float64) (x, y, z float64) {
	phi := latDeg * math.Pi / 180
	lambda := lonDeg * math.Pi / 180
	e2 := 1 - (b*b)/(a*a)
	sinPhi, cosPhi := math.Sin(phi), math.Cos(phi)
	nu := a / math.Sqrt(1-e2*sinPhi*sinPhi)
	return nu * cosPhi * math.Cos(lambda), nu * cosPhi * math.Sin(lambda), (1 - e2) * nu * sinPhi
}

func fromCartesian(x, y, z, a, b float64) (latDeg, lonDeg float64) {
	e2 := 1 - (b*b)/(a*a)
	p := math.Hypot(x, y)
	phi := math.Atan2(z, p*(1-e2))
	for i := 0; i < 10; i++ {
		sinPhi := math.Sin(phi)
		nu := a / math.Sqrt(1-e2*sinPhi*sinPhi)
		next := math.Atan2(z+e2*nu*sinPhi, p)
		if math.Abs(next-phi) < 1e-12 {
			phi = next
			break
		}
		phi = next
	}
	return phi * 180 / math.Pi, math.Atan2(y, x) * 180 / math.Pi
}
