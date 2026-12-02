package main

import "testing"

func TestParseGGA(t *testing.T) {
	good := "GGA,225717.00,4203.28449,N,07106.06202,W,1,06,4.3,41.36,M,-29.31,M,,*71"
	f := parseGGA(good)
	if !f.ok || f.sats != 6 {
		t.Fatalf("valid GGA rejected: %+v", f)
	}
	if f.lat < 42.0547 || f.lat > 42.0548 || f.lon > -71.1010 || f.lon < -71.1011 {
		t.Fatalf("coords: %+v", f)
	}
	if f := parseGGA("GGA,225717.00,,,,,0,00,2.3,,,,,,*65"); f.ok {
		t.Fatal("no-fix accepted")
	}
	if f := parseGGA("GGA,junk"); f.ok {
		t.Fatal("junk accepted")
	}
	a := fix{lat: 42.05474, lon: -71.10103, ok: true}
	b := fix{lat: 42.05519, lon: -71.10103, ok: true} // ~50 m north
	if d := distMeters(a, b); d < 45 || d > 55 {
		t.Fatalf("distance %v m", d)
	}
}
