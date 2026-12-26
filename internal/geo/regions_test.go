package geo

import "testing"

func TestRegionFromIP(t *testing.T) {
	cases := []struct {
		name string
		ip   string
		want string
	}{
		{"empty", "", RegionUnknown},
		{"garbage", "not-an-ip", RegionUnknown},
		{"loopback", "127.0.0.1", RegionUnknown},
		{"rfc1918", "192.168.1.1", RegionUnknown},
		// Well-known public IPs whose country we can rely on remaining
		// stable across iploc db updates (Google / Cloudflare anycast).
		{"google-dns-us", "8.8.8.8", RegionUSCentral},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RegionFromIP(tc.ip)
			if got != tc.want {
				t.Errorf("RegionFromIP(%q) = %q, want %q", tc.ip, got, tc.want)
			}
		})
	}
}

func TestRegionForCountry(t *testing.T) {
	cases := []struct {
		name string
		cc   string
		want string
	}{
		// No estimate beats a wrong one: an unlisted country is unknown, not us-east.
		{"unlisted-south-africa", "ZA", RegionUnknown},
		{"unlisted-egypt", "EG", RegionUnknown},
		{"unknown-marker", "ZZ", RegionUnknown},
		{"none", "", RegionUnknown},
		// The Caribbean and Central America route through the US East Coast.
		{"caribbean-jamaica", "JM", RegionUSEast},
		{"caribbean-dominican-republic", "DO", RegionUSEast},
		{"caribbean-puerto-rico", "PR", RegionUSEast},
		{"central-america-panama", "PA", RegionUSEast},
		{"central-america-guatemala", "GT", RegionUSEast},
		// Unchanged buckets.
		{"united-states", "US", RegionUSCentral},
		{"mexico", "MX", RegionUSCentral},
		{"brazil", "BR", RegionSA},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := regionForCountry(tc.cc); got != tc.want {
				t.Errorf("regionForCountry(%q) = %q, want %q", tc.cc, got, tc.want)
			}
		})
	}
}

func TestCountryCodeDropsTheUnknownMarker(t *testing.T) {
	cases := map[string]string{"ZZ": "", "zz": "", "": "", "USA": "", "us": "US", "JM": "JM"}
	for raw, want := range cases {
		if got := countryCode(raw); got != want {
			t.Errorf("countryCode(%q) = %q, want %q", raw, got, want)
		}
	}
}

func mustOverride(t *testing.T, cidr, country string) Override {
	t.Helper()
	ov, err := ParseOverride(cidr, country)
	if err != nil {
		t.Fatalf("ParseOverride(%q, %q): %v", cidr, country, err)
	}
	return ov
}

func TestParseOverride(t *testing.T) {
	ov := mustOverride(t, " 203.0.113.77/24 ", "do")
	if ov.Prefix.String() != "203.0.113.0/24" || ov.Country != "DO" {
		t.Fatalf("parsed %v %q, want 203.0.113.0/24 DO", ov.Prefix, ov.Country)
	}
	if ov := mustOverride(t, "2001:db8::/32", "JM"); ov.Prefix.String() != "2001:db8::/32" {
		t.Fatalf("IPv6 parsed as %v", ov.Prefix)
	}
	// an IPv4-mapped network is kept in IPv4 form
	if ov := mustOverride(t, "::ffff:198.51.100.0/120", "PR"); ov.Prefix.String() != "198.51.100.0/24" {
		t.Fatalf("mapped network parsed as %v", ov.Prefix)
	}
	for _, bad := range [][2]string{
		{"203.0.113.7", "DO"},    // an address, not a network
		{"203.0.113.0/33", "DO"}, // no such mask
		{"not-a-cidr", "DO"},
		{"203.0.113.0/24", ""},    // no country
		{"203.0.113.0/24", "DOM"}, // three letters
		{"203.0.113.0/24", "D1"},  // not letters
		{"203.0.113.0/24", "ZZ"},  // the database's "no country"
		{"::ffff:0.0.0.0/64", "PR"},
	} {
		if _, err := ParseOverride(bad[0], bad[1]); err == nil {
			t.Errorf("ParseOverride(%q, %q) accepted", bad[0], bad[1])
		}
	}
}

func TestCountryOverrides(t *testing.T) {
	ov := Overrides{
		mustOverride(t, "203.0.113.0/24", "DO"),
		mustOverride(t, "203.0.113.128/25", "PR"), // more specific wins
		mustOverride(t, "203.0.113.0/24", "JM"),   // same size as the first: the first wins
		mustOverride(t, "2001:db8::/32", "BR"),
		mustOverride(t, "10.0.0.0/8", "US"), // even a private network, for test rigs
		mustOverride(t, "8.8.8.0/24", "CA"), // overrides the database
	}
	cases := map[string]string{
		"203.0.113.5":        "DO",
		"203.0.113.200":      "PR",
		"::ffff:203.0.113.5": "DO",
		"2001:db8::1":        "BR",
		"10.1.2.3":           "US",
		"8.8.8.8":            "CA",
		"8.8.4.4":            "US", // outside every override: the database's answer
		"192.168.1.1":        "",
		"":                   "",
		"garbage":            "",
	}
	for ip, want := range cases {
		if got := CountryFromIPWith(ip, ov); got != want {
			t.Errorf("CountryFromIPWith(%q) = %q, want %q", ip, got, want)
		}
	}
	// no overrides: just the database
	if got := CountryFromIPWith("8.8.8.8", nil); got != CountryFromIP("8.8.8.8") || got != "US" {
		t.Fatalf("without overrides 8.8.8.8 = %q", got)
	}
	if RegionForCountry("DO") != RegionUSEast || RegionForCountry("ZA") != RegionUnknown {
		t.Fatal("RegionForCountry disagrees with the table")
	}
}

func TestRefineNorthAmerica(t *testing.T) {
	cases := []struct {
		name   string
		region string
		tzSec  int
		want   string
	}{
		{"eastern", RegionUSCentral, -5 * 3600, RegionUSEast},
		{"atlantic-canada", RegionUSCentral, -4 * 3600, RegionUSEast},
		{"central", RegionUSCentral, -6 * 3600, RegionUSCentral},
		{"mountain-goes-west", RegionUSCentral, -7 * 3600, RegionUSWest},
		{"pacific", RegionUSCentral, -8 * 3600, RegionUSWest},
		{"hawaii", RegionUSCentral, -10 * 3600, RegionUSWest},
		{"absent-offset", RegionUSCentral, 0, RegionUSCentral},
		{"non-na-untouched", RegionEUWest, -5 * 3600, RegionEUWest},
		{"caribbean-untouched", RegionUSEast, -4 * 3600, RegionUSEast},
		{"unknown-stays-unknown", RegionUnknown, -5 * 3600, RegionUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RefineNorthAmerica(tc.region, tc.tzSec)
			if got != tc.want {
				t.Errorf("RefineNorthAmerica(%q, %d) = %q, want %q", tc.region, tc.tzSec, got, tc.want)
			}
		})
	}
}
