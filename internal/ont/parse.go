package ont

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ParseError reports output that does not match the format captured from the ONT.
type ParseError struct {
	Command string
	Reason  string
}

func (e *ParseError) Error() string { return fmt.Sprintf("parse %q: %s", e.Command, e.Reason) }

// fields splits "label <sep> value" lines. Label and value are trimmed and
// lines without sep are skipped. Only the first sep splits, so values may
// contain it (IPv6 addresses, "Wifi:64:68").
func fields(body, sep string) map[string]string {
	m := make(map[string]string)
	for _, line := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(line, sep)
		if !ok {
			continue
		}
		if k = strings.TrimSpace(k); k != "" {
			m[k] = strings.TrimSpace(v)
		}
	}
	return m
}

// unavailable reports the ONT's "not available" markers. They are not zero.
func unavailable(v string) bool { return v == "" || v == "--" || v == "-" }

// ParseVersion parses "display version".
func ParseVersion(body string) (*Version, error) {
	f := fields(body, "=")
	v := &Version{
		Hardware:        f["hardware version"],
		MainSoftware:    f["main software version"],
		StandbySoftware: f["standby software version"],
		Uboot:           f["uboot version"],
	}
	if v.Hardware == "" || v.MainSoftware == "" {
		return nil, &ParseError{CmdVersion, "missing hardware or main software version"}
	}
	return v, nil
}

var uptimeRE = regexp.MustCompile(`^(?:(\d+)\s*day\(s\)\s*)?(\d+):([0-5]\d):([0-5]\d)$`)

// ParseDeviceInfo parses "display deviceInfo", keeping only ModelName and
// UpTime. The other fields include the serial number and are dropped.
func ParseDeviceInfo(body string) (*Device, error) {
	f := fields(body, "=")
	model, up := f["ModelName"], f["UpTime"]
	if model == "" || up == "" {
		return nil, &ParseError{CmdDeviceInfo, "missing ModelName or UpTime"}
	}
	secs, err := parseUptime(up)
	if err != nil {
		return nil, &ParseError{CmdDeviceInfo, err.Error()}
	}
	return &Device{Model: model, UptimeSeconds: secs}, nil
}

// parseUptime reads "8 day(s) 03:00:58" (the day part is optional).
func parseUptime(s string) (int64, error) {
	m := uptimeRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("unrecognised uptime %q", s)
	}
	n := make([]int64, 4)
	for i, part := range m[1:] {
		if part != "" {
			n[i], _ = strconv.ParseInt(part, 10, 64) // digits only, guaranteed by the regexp
		}
	}
	return n[0]*86400 + n[1]*3600 + n[2]*60 + n[3], nil
}

// ParseOptic parses "display optic". The vendor serial number is dropped.
func ParseOptic(body string) (*Optic, error) {
	f := fields(body, ":")
	link := f["LinkStatus"]
	if link == "" {
		return nil, &ParseError{CmdOptic, "missing LinkStatus"}
	}
	if _, ok := f["RxPower"]; !ok {
		return nil, &ParseError{CmdOptic, "missing RxPower"}
	}
	o := &Optic{LinkStatus: link}
	for _, m := range []struct {
		key string
		dst **float64
	}{
		{"RxPower", &o.RxPowerDBm},
		{"TxPower", &o.TxPowerDBm},
		{"Bias", &o.BiasMA},
		{"Voltage", &o.VoltageMV},
		{"Temperature", &o.TemperatureC},
	} {
		raw, ok := f[m.key]
		if !ok {
			continue
		}
		v, err := measurement(raw)
		if err != nil {
			return nil, &ParseError{CmdOptic, fmt.Sprintf("%s: %v", m.key, err)}
		}
		*m.dst = v
	}
	return o, nil
}

// measurement reads "-16.04 (dBm)" or " 2.36 (dBm)"; "--" yields nil.
func measurement(raw string) (*float64, error) {
	v := strings.TrimSpace(raw)
	if i := strings.IndexByte(v, '('); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	if unavailable(v) {
		return nil, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return nil, fmt.Errorf("not a number: %q", raw)
	}
	return &f, nil
}

// ParseBoardTemperatures parses "display board-temperatures": "label:value"
// lines where Wifi carries one value per radio ("Wifi:64:68") and "-" means
// no sensor.
func ParseBoardTemperatures(body string) (*Temperatures, error) {
	t := &Temperatures{}
	seen := false
	for _, line := range strings.Split(body, "\n") {
		label, rest, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		var vals []float64
		for _, part := range strings.Split(rest, ":") {
			p := strings.TrimSpace(part)
			if unavailable(p) {
				continue
			}
			f, err := strconv.ParseFloat(p, 64)
			if err != nil {
				return nil, &ParseError{CmdBoardTemps, fmt.Sprintf("%s: not a number %q", label, p)}
			}
			vals = append(vals, f)
		}
		switch strings.ToLower(strings.TrimSpace(label)) {
		case "opt":
			t.OpticC, seen = first(vals), true
		case "soc":
			t.SoCC, seen = first(vals), true
		case "wifi":
			t.WiFiC = vals
		}
	}
	if !seen {
		return nil, &ParseError{CmdBoardTemps, "missing Opt and Soc"}
	}
	return t, nil
}

func first(v []float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	return &v[0]
}

// ParseWANDetail parses "display waninfo all detail" and returns the INTERNET
// interface. HW Addr, IPv6 GUA and IPv6 LLA are dropped: the MAC address and
// interface identifiers identify the device.
func ParseWANDetail(body string) (*WAN, error) {
	blocks := wanBlocks(body)
	if len(blocks) == 0 {
		return nil, &ParseError{CmdWANDetail, "no WAN interface blocks"}
	}
	b := pickInternet(blocks)
	if b == nil {
		return nil, &ParseError{CmdWANDetail, "no INTERNET interface"}
	}
	addr, class, err := ClassifyIPv4(b["IPv4 Address"])
	if err != nil {
		return nil, &ParseError{CmdWANDetail, err.Error()}
	}
	w := &WAN{
		Interface:     b["Interface"],
		Status:        b["Status"],
		VLAN:          b["VLAN"],
		IPAcquisition: b["IP Acquisition"],
		IPv4:          addr,
		IPv4Class:     class,
		BehindCGNAT:   class.BehindCGNAT(),
	}
	if !unavailable(b["IPv6 Prefix"]) {
		w.HasIPv6Prefix = true
	}
	if mtu, err := strconv.Atoi(b["MTU"]); err == nil {
		w.MTU = mtu
	}
	return w, nil
}

// wanBlocks splits the output on its dashed separator lines. Each line is
// "Label<padding>:value" with no space after the colon.
func wanBlocks(body string) []map[string]string {
	var blocks []map[string]string
	cur := map[string]string{}
	flush := func() {
		if cur["Interface"] != "" {
			blocks = append(blocks, cur)
		}
		cur = map[string]string{}
	}
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if len(t) >= 10 && strings.Trim(t, "-") == "" {
			flush()
			continue
		}
		if k, v, ok := strings.Cut(t, ":"); ok {
			cur[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	flush()
	return blocks
}

func pickInternet(blocks []map[string]string) map[string]string {
	for _, b := range blocks {
		if b["Interface"] == "INTERNET" {
			return b
		}
	}
	for _, b := range blocks {
		if strings.Contains(b["Service Type"], "INTERNET") {
			return b
		}
	}
	return nil
}

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10") // RFC 6598

// notRoutable are IANA special-purpose IPv4 blocks that Go reports as
// global unicast but that can never be a reachable WAN address. The
// documentation blocks (TEST-NET) are not listed: tests use them as
// stand-ins for public addresses.
var notRoutable = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // "this network"
	netip.MustParsePrefix("192.0.0.0/24"),  // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),   // reserved, includes broadcast
}

// ClassifyIPv4 reads "10.0.2.111/32", a bare address, or "--" and says
// whether the address is publicly reachable:
//   - rfc1918: 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 (private; an ISP
//     that hands one out runs carrier NAT)
//   - rfc6598: 100.64.0.0/10 (shared address space reserved for CGNAT)
//   - public: any other routable unicast address
//
// Both rfc1918 and rfc6598 mean the line is behind CGNAT.
func ClassifyIPv4(v string) (string, AddressClass, error) {
	v = strings.TrimSpace(v)
	if unavailable(v) {
		return "", ClassNone, nil
	}
	addr, err := netip.ParseAddr(v)
	if p, perr := netip.ParsePrefix(v); perr == nil {
		addr, err = p.Addr(), nil
	}
	if err != nil || !addr.Is4() {
		return "", "", fmt.Errorf("invalid IPv4 address %q", v)
	}
	switch {
	case addr.IsPrivate():
		return addr.String(), ClassRFC1918, nil
	case sharedAddressSpace.Contains(addr):
		return addr.String(), ClassRFC6598, nil
	case !addr.IsGlobalUnicast() || slices.ContainsFunc(notRoutable, func(p netip.Prefix) bool { return p.Contains(addr) }):
		return addr.String(), ClassOther, nil
	default:
		return addr.String(), ClassPublic, nil
	}
}

// ParsePONStatistics parses "display pon statistics". Counters are unsigned
// 64-bit; lines end with two spaces of padding.
func ParsePONStatistics(body string) (*PONStats, error) {
	f := fields(body, ":")
	p := &PONStats{}
	for _, c := range []struct {
		key      string
		dst      *uint64
		required bool
	}{
		{"Rx octets", &p.RxOctets, true},
		{"Tx octets", &p.TxOctets, true},
		{"Rx packets", &p.RxPackets, true},
		{"Tx packets", &p.TxPackets, true},
		{"Dropped packets", &p.DroppedPackets, false},
	} {
		raw, ok := f[c.key]
		if !ok {
			if c.required {
				return nil, &ParseError{CmdPONStats, "missing " + c.key}
			}
			continue
		}
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return nil, &ParseError{CmdPONStats, fmt.Sprintf("%s: not an unsigned integer %q", c.key, raw)}
		}
		*c.dst = n
	}
	return p, nil
}
