// Package geo maps a public IP address to a coarse region code that the
// lobby exposes to other clients for ping estimation, plus the ISO country
// code that drives the client's flag display (Fightcade-style).
//
// Privacy: the underlying lookup uses an embedded country-level database
// (phuslu/iploc). We deliberately do NOT use a city-level database — the
// most precise thing other clients ever see is the country flag; nothing
// below country level is looked up or stored. Operator overrides (lobby.json
// geoOverrides) pin whole networks to a country, so they are country-level
// too.
package geo

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/phuslu/iploc"
)

// Region codes are the canonical strings the lobby protocol uses. They must
// stay in sync with the client's LobbyRegions matrix.
const (
	RegionUSEast    = "us-east"
	RegionUSCentral = "us-central"
	RegionUSWest    = "us-west"
	RegionSA        = "sa"
	RegionEUWest    = "eu-west"
	RegionEUEast    = "eu-east"
	RegionAsiaEast  = "asia-east"
	RegionAsiaSE    = "asia-se"
	RegionOceania   = "oceania"

	// RegionUnknown is returned when the IP is private, malformed, or maps to
	// a country we haven't mapped. Clients show no ping estimate for it: the
	// old us-east guess told players in Africa or the Middle East that they
	// were 30 ms from New York.
	RegionUnknown = ""
)

// countryToRegion buckets ISO 3166-1 alpha-2 codes into the lobby's regions.
// We can't subdivide the US into east/west/central from country data alone
// (that would need a city-level db), so all US IPs collapse to us-central
// as a midpoint compromise.
var countryToRegion = map[string]string{
	// North America — collapsed to us-central since country-only data can't
	// tell us east vs west coast. Better to be 40ms off either way than
	// 80ms off in one direction.
	"US": RegionUSCentral,
	"CA": RegionUSCentral,
	"MX": RegionUSCentral,

	// Central America and the Caribbean (with Bermuda): their traffic to the
	// US goes through Miami and the East Coast, so us-east is the honest
	// guess. Listed so they don't fall through to RegionUnknown.
	"BZ": RegionUSEast, "GT": RegionUSEast, "SV": RegionUSEast,
	"HN": RegionUSEast, "NI": RegionUSEast, "CR": RegionUSEast,
	"PA": RegionUSEast,
	"CU": RegionUSEast, "JM": RegionUSEast, "HT": RegionUSEast,
	"DO": RegionUSEast, "PR": RegionUSEast, "BS": RegionUSEast,
	"BB": RegionUSEast, "TT": RegionUSEast, "AG": RegionUSEast,
	"DM": RegionUSEast, "GD": RegionUSEast, "KN": RegionUSEast,
	"LC": RegionUSEast, "VC": RegionUSEast, "AW": RegionUSEast,
	"CW": RegionUSEast, "SX": RegionUSEast, "BQ": RegionUSEast,
	"KY": RegionUSEast, "TC": RegionUSEast, "VG": RegionUSEast,
	"VI": RegionUSEast, "AI": RegionUSEast, "MS": RegionUSEast,
	"BL": RegionUSEast, "MF": RegionUSEast, "GP": RegionUSEast,
	"MQ": RegionUSEast, "BM": RegionUSEast,

	// South America
	"BR": RegionSA, "AR": RegionSA, "CL": RegionSA, "CO": RegionSA,
	"PE": RegionSA, "VE": RegionSA, "EC": RegionSA, "BO": RegionSA,
	"PY": RegionSA, "UY": RegionSA, "GY": RegionSA, "SR": RegionSA,
	"GF": RegionSA, "FK": RegionSA,

	// Western / Northern / Southern Europe
	"GB": RegionEUWest, "IE": RegionEUWest, "FR": RegionEUWest,
	"BE": RegionEUWest, "NL": RegionEUWest, "LU": RegionEUWest,
	"DE": RegionEUWest, "AT": RegionEUWest, "CH": RegionEUWest,
	"IT": RegionEUWest, "ES": RegionEUWest, "PT": RegionEUWest,
	"DK": RegionEUWest, "NO": RegionEUWest, "SE": RegionEUWest,
	"FI": RegionEUWest, "IS": RegionEUWest, "MT": RegionEUWest,
	"MC": RegionEUWest, "LI": RegionEUWest, "AD": RegionEUWest,
	"SM": RegionEUWest, "VA": RegionEUWest, "GI": RegionEUWest,
	"FO": RegionEUWest, "GL": RegionEUWest,

	// Eastern Europe + Balkans + Turkey
	"PL": RegionEUEast, "CZ": RegionEUEast, "SK": RegionEUEast,
	"HU": RegionEUEast, "RO": RegionEUEast, "BG": RegionEUEast,
	"GR": RegionEUEast, "RU": RegionEUEast, "UA": RegionEUEast,
	"BY": RegionEUEast, "MD": RegionEUEast, "LT": RegionEUEast,
	"LV": RegionEUEast, "EE": RegionEUEast, "RS": RegionEUEast,
	"HR": RegionEUEast, "SI": RegionEUEast, "BA": RegionEUEast,
	"MK": RegionEUEast, "AL": RegionEUEast, "ME": RegionEUEast,
	"XK": RegionEUEast, "TR": RegionEUEast, "CY": RegionEUEast,
	"GE": RegionEUEast, "AM": RegionEUEast, "AZ": RegionEUEast,

	// East Asia
	"JP": RegionAsiaEast, "KR": RegionAsiaEast, "CN": RegionAsiaEast,
	"HK": RegionAsiaEast, "TW": RegionAsiaEast, "MO": RegionAsiaEast,
	"MN": RegionAsiaEast, "KP": RegionAsiaEast,

	// Southeast Asia + Indian subcontinent (closer to SE than East routing-wise)
	"TH": RegionAsiaSE, "VN": RegionAsiaSE, "SG": RegionAsiaSE,
	"MY": RegionAsiaSE, "ID": RegionAsiaSE, "PH": RegionAsiaSE,
	"KH": RegionAsiaSE, "LA": RegionAsiaSE, "MM": RegionAsiaSE,
	"BN": RegionAsiaSE, "TL": RegionAsiaSE, "IN": RegionAsiaSE,
	"PK": RegionAsiaSE, "BD": RegionAsiaSE, "LK": RegionAsiaSE,
	"NP": RegionAsiaSE, "BT": RegionAsiaSE, "MV": RegionAsiaSE,

	// Oceania
	"AU": RegionOceania, "NZ": RegionOceania, "FJ": RegionOceania,
	"PG": RegionOceania, "SB": RegionOceania, "NC": RegionOceania,
	"VU": RegionOceania, "WS": RegionOceania, "TO": RegionOceania,
	"KI": RegionOceania, "TV": RegionOceania, "NR": RegionOceania,
	"PW": RegionOceania, "FM": RegionOceania, "MH": RegionOceania,

	// Africa, the Middle East, and anything not above is RegionUnknown: no
	// estimate beats a wrong one.
}

// RegionFromIP resolves a string IP (as captured from the client's WS
// connection) to a region code. Empty/invalid/private IPs, and countries
// the table doesn't list, map to RegionUnknown. The country code is
// consulted internally but never returned — callers only see the bucketed
// region.
func RegionFromIP(ipStr string) string {
	return regionForCountry(CountryFromIP(ipStr))
}

// RegionForCountry buckets an upper-case country code (as CountryFromIP
// returns it) into a region, RegionUnknown when the table doesn't list it.
func RegionForCountry(cc string) string { return regionForCountry(cc) }

// regionForCountry buckets an upper-case country code, "" when unknown.
func regionForCountry(cc string) string {
	if region, ok := countryToRegion[cc]; ok {
		return region
	}
	return RegionUnknown
}

// RefineNorthAmerica splits the country-level North America bucket into
// east/central/west using the client's self-reported standard (non-DST) UTC
// offset — country-level IP data cannot tell coasts apart, but the OS clock
// can: New York -5h, Chicago -6h, Denver/Phoenix -7h, Los Angeles -8h.
// Mountain (-7h) goes west: a mountain player mislabelled "central" makes an
// east-coast viewer expect ~40 ms where reality is ~70; "west" predicts 80.
// Offsets are seconds east of UTC (negative in the Americas); an absent
// offset (0) leaves the bucket unchanged. Only the collapsed us-central
// bucket is ever refined, so other regions are untouched.
func RefineNorthAmerica(region string, tzOffsetSeconds int) string {
	if region != RegionUSCentral || tzOffsetSeconds == 0 {
		return region
	}
	switch {
	case tzOffsetSeconds >= -5*3600:
		return RegionUSEast
	case tzOffsetSeconds >= -6*3600:
		return RegionUSCentral
	default:
		return RegionUSWest
	}
}

// CountryFromIP resolves a string IP to its ISO 3166-1 alpha-2 country code
// (upper-case), or "" when the IP is empty, invalid, private, or unknown.
// Clients render this as a flag next to the player's name.
func CountryFromIP(ipStr string) string {
	return CountryFromIPWith(ipStr, nil)
}

// CountryFromIPWith is CountryFromIP with operator overrides consulted first:
// an address inside one of them gets that override's country, whatever the
// database says (private and loopback addresses included, which helps a
// local test rig).
func CountryFromIPWith(ipStr string, overrides Overrides) string {
	if ipStr == "" {
		return ""
	}
	if cc, ok := overrides.Lookup(ipStr); ok {
		return cc
	}
	ip := net.ParseIP(ipStr)
	if ip == nil || !isPublicUnicast(ip) {
		return ""
	}
	return countryCode(iploc.Country(ip))
}

// Override pins the addresses of one network to a country, for networks the
// database places wrongly. Country-level only, like the database.
type Override struct {
	Prefix  netip.Prefix
	Country string // upper-case ISO 3166-1 alpha-2
}

// Overrides is a list of Override; the most specific network holding an
// address wins, and the first listed among equally specific ones.
type Overrides []Override

// ParseOverride checks one override: cidr is an IPv4 or IPv6 network such
// as "203.0.113.0/24" (host bits are ignored), country a two-letter code in
// either case. ZZ, the database's "no country", is refused.
func ParseOverride(cidr, country string) (Override, error) {
	p, err := netip.ParsePrefix(strings.TrimSpace(cidr))
	if err != nil {
		return Override{}, fmt.Errorf("cidr %q is not a network like 203.0.113.0/24", cidr)
	}
	if p.Addr().Is4In6() {
		// ::ffff:a.b.c.d/n names IPv4 addresses; keep it in IPv4 form so it
		// matches them.
		bits := p.Bits() - 96
		if bits < 0 {
			return Override{}, fmt.Errorf("cidr %q is wider than the IPv4 space it maps", cidr)
		}
		p = netip.PrefixFrom(p.Addr().Unmap(), bits)
	}
	cc := strings.ToUpper(strings.TrimSpace(country))
	if len(cc) != 2 || cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' || cc == "ZZ" {
		return Override{}, fmt.Errorf("country %q is not a two-letter country code", country)
	}
	return Override{Prefix: p.Masked(), Country: cc}, nil
}

// Lookup returns the country of the most specific override holding ipStr.
func (o Overrides) Lookup(ipStr string) (string, bool) {
	if len(o) == 0 {
		return "", false
	}
	addr, err := netip.ParseAddr(ipStr)
	if err != nil {
		return "", false
	}
	addr = addr.Unmap().WithZone("")
	best := -1
	for i, ov := range o {
		if ov.Prefix.Contains(addr) && (best < 0 || ov.Prefix.Bits() > o[best].Prefix.Bits()) {
			best = i
		}
	}
	if best < 0 {
		return "", false
	}
	return o[best].Country, true
}

// countryCode is the lookup's answer as a country code, "" when it has none.
// The database answers ZZ for an address it can't place; that's no country,
// and clients would draw it as one.
func countryCode(raw string) string {
	if len(raw) != 2 {
		return ""
	}
	cc := strings.ToUpper(raw)
	if cc == "ZZ" {
		return ""
	}
	return cc
}

// isPublicUnicast filters out loopback, link-local, multicast, and RFC1918
// ranges that would never have a useful geo answer anyway.
func isPublicUnicast(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() ||
		ip.IsUnspecified() || ip.IsPrivate() {
		return false
	}
	return true
}
