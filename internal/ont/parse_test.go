package ont

import (
	"errors"
	"strings"
	"testing"

	"github.com/khorihutama/rumahnet/internal/ont/onttest"
)

// body runs a capture through the same cleaning as a live session, with the
// CRLF line endings and trailing prompt the ONT sends.
func body(t *testing.T, cmd, fixture string) string {
	t.Helper()
	raw := strings.ReplaceAll(onttest.Fixture(fixture), "\n", "\r\n") + prompt
	out, err := cleanOutput(cmd, raw)
	if err != nil {
		t.Fatalf("cleanOutput: %v", err)
	}
	return out
}

func eqf(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %v", name, want)
	}
	if *got != want {
		t.Fatalf("%s = %v, want %v", name, *got, want)
	}
}

func TestParseVersion(t *testing.T) {
	v, err := ParseVersion(body(t, CmdVersion, "version.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := Version{Hardware: "1A3D.C", MainSoftware: "V5R020C10S246", StandbySoftware: "V5R020C10S246", Uboot: "2020.01"}
	if *v != want {
		t.Fatalf("got %+v, want %+v", *v, want)
	}
	if _, err := ParseVersion("success!"); err == nil {
		t.Fatal("expected error for output without versions")
	}
}

func TestParseDeviceInfoKeepsOnlyModelAndUptime(t *testing.T) {
	d, err := ParseDeviceInfo(body(t, CmdDeviceInfo, "deviceinfo.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Model != "HG8245W5-6T" {
		t.Fatalf("model = %q", d.Model)
	}
	if want := int64(8*86400 + 3*3600 + 0*60 + 58); d.UptimeSeconds != want {
		t.Fatalf("uptime = %d, want %d", d.UptimeSeconds, want)
	}
}

func TestParseUptime(t *testing.T) {
	for in, want := range map[string]int64{
		"8 day(s) 03:00:58": 8*86400 + 3*3600 + 58,
		"0 day(s) 00:00:05": 5,
		"12:34:56":          12*3600 + 34*60 + 56,
	} {
		got, err := parseUptime(in)
		if err != nil || got != want {
			t.Errorf("parseUptime(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "8 days", "1981-01-09 03:00:55+00:00", "03:61:00"} {
		if _, err := parseUptime(bad); err == nil {
			t.Errorf("parseUptime(%q) succeeded, want error", bad)
		}
	}
}

func TestParseOptic(t *testing.T) {
	o, err := ParseOptic(body(t, CmdOptic, "optic.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if o.LinkStatus != "ok" {
		t.Fatalf("link = %q", o.LinkStatus)
	}
	eqf(t, "rx", o.RxPowerDBm, -16.04)
	eqf(t, "tx", o.TxPowerDBm, 2.36) // capture has an extra space before the number
	eqf(t, "bias", o.BiasMA, 8)
	eqf(t, "voltage", o.VoltageMV, 3312)
	eqf(t, "temp", o.TemperatureC, 48)
}

func TestParseOpticLinkDownValuesAreNilNotZero(t *testing.T) {
	o, err := ParseOptic("LinkStatus  : no signal\nRxPower      : -- (dBm)\nTxPower      : -- (dBm)\n")
	if err != nil {
		t.Fatal(err)
	}
	if o.RxPowerDBm != nil || o.TxPowerDBm != nil {
		t.Fatalf("want nil for --, got rx=%v tx=%v", o.RxPowerDBm, o.TxPowerDBm)
	}
	if _, err := ParseOptic("LinkStatus  : ok\nRxPower      : abc (dBm)\n"); err == nil {
		t.Fatal("want error for non-numeric RxPower")
	}
	if _, err := ParseOptic("Voltage      : 3312 (mV)\n"); err == nil {
		t.Fatal("want error without LinkStatus")
	}
}

func TestParseBoardTemperatures(t *testing.T) {
	tm, err := ParseBoardTemperatures(body(t, CmdBoardTemps, "board-temperatures.txt"))
	if err != nil {
		t.Fatal(err)
	}
	eqf(t, "opt", tm.OpticC, 48)
	eqf(t, "soc", tm.SoCC, 72)
	if len(tm.WiFiC) != 2 || tm.WiFiC[0] != 64 || tm.WiFiC[1] != 68 {
		t.Fatalf("wifi = %v, want [64 68]", tm.WiFiC)
	}
	if _, err := ParseBoardTemperatures("Fpga:-\n"); err == nil {
		t.Fatal("want error without Opt/Soc")
	}
}

func TestParseWANDetailCaptured(t *testing.T) {
	w, err := ParseWANDetail(body(t, CmdWANDetail, "waninfo-detail.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := WAN{
		Interface:     "INTERNET",
		Status:        "Enable",
		VLAN:          "200",
		IPAcquisition: "PPPoE(IPv4)/None(IPv6)",
		IPv4:          "10.0.2.111",
		IPv4Class:     ClassRFC1918,
		BehindCGNAT:   true,
		HasIPv6Prefix: true,
		MTU:           1492,
	}
	if *w != want {
		t.Fatalf("got %+v\nwant %+v", *w, want)
	}
}

func TestParseWANDetailPicksInternetAmongThree(t *testing.T) {
	w, err := ParseWANDetail(body(t, CmdWANDetail, "waninfo-detail-3wan.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if w.Interface != "INTERNET" || w.VLAN != "200" || w.IPv4 != "10.0.2.111" {
		t.Fatalf("picked wrong block: %+v", *w)
	}
}

func TestParseWANDetailDropsIdentifiers(t *testing.T) {
	w, err := ParseWANDetail(body(t, CmdWANDetail, "waninfo-detail.txt"))
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ToUpper(w.Interface + w.Status + w.VLAN + w.IPAcquisition + w.IPv4)
	if strings.Contains(s, "XX:XX") || strings.Contains(s, "FE80") {
		t.Fatalf("identifier leaked into WAN: %+v", *w)
	}
}

func TestParseWANDetailNoAddress(t *testing.T) {
	out := "------------------------------------------------------------------------------------------------\n" +
		"Interface             :INTERNET\nStatus                :Enable\nIPv4 Address          :--\n" +
		"------------------------------------------------------------------------------------------------\n"
	w, err := ParseWANDetail(out)
	if err != nil {
		t.Fatal(err)
	}
	if w.IPv4 != "" || w.IPv4Class != ClassNone || w.BehindCGNAT {
		t.Fatalf("got %+v", *w)
	}
	if _, err := ParseWANDetail("wan number: 0\n"); err == nil {
		t.Fatal("want error without blocks")
	}
}

func TestClassifyIPv4(t *testing.T) {
	for in, want := range map[string]struct {
		addr  string
		class AddressClass
	}{
		"10.0.2.111/32":   {"10.0.2.111", ClassRFC1918},
		"172.20.1.1":      {"172.20.1.1", ClassRFC1918},
		"192.168.1.10/24": {"192.168.1.10", ClassRFC1918},
		"100.64.0.1/32":   {"100.64.0.1", ClassRFC6598},
		"100.127.255.254": {"100.127.255.254", ClassRFC6598},
		"100.128.0.1":     {"100.128.0.1", ClassPublic},
		"203.0.113.56/32": {"203.0.113.56", ClassPublic},
		"169.254.1.1":     {"169.254.1.1", ClassOther},
		// range boundaries
		"10.255.255.255":  {"10.255.255.255", ClassRFC1918},
		"11.0.0.1":        {"11.0.0.1", ClassPublic},
		"172.15.255.255":  {"172.15.255.255", ClassPublic},
		"172.16.0.0":      {"172.16.0.0", ClassRFC1918},
		"172.31.255.255":  {"172.31.255.255", ClassRFC1918},
		"172.32.0.0":      {"172.32.0.0", ClassPublic},
		"192.167.255.255": {"192.167.255.255", ClassPublic},
		"192.168.255.255": {"192.168.255.255", ClassRFC1918},
		"192.169.0.0":     {"192.169.0.0", ClassPublic},
		"100.63.255.255":  {"100.63.255.255", ClassPublic},
		"100.64.0.0":      {"100.64.0.0", ClassRFC6598},
		// special-purpose blocks are never a reachable WAN address
		"0.1.2.3":         {"0.1.2.3", ClassOther},
		"192.0.0.9":       {"192.0.0.9", ClassOther},
		"198.18.0.1":      {"198.18.0.1", ClassOther},
		"198.19.255.255":  {"198.19.255.255", ClassOther},
		"198.20.0.1":      {"198.20.0.1", ClassPublic},
		"240.0.0.1":       {"240.0.0.1", ClassOther},
		"255.255.255.255": {"255.255.255.255", ClassOther},
		"224.0.0.1":       {"224.0.0.1", ClassOther},
		"127.0.0.1":       {"127.0.0.1", ClassOther},
		"--":              {"", ClassNone},
	} {
		addr, class, err := ClassifyIPv4(in)
		if err != nil || addr != want.addr || class != want.class {
			t.Errorf("ClassifyIPv4(%q) = %q, %q, %v; want %q, %q", in, addr, class, err, want.addr, want.class)
		}
	}
	for _, bad := range []string{"2001:db8::1", "10.0.0", "abc"} {
		if _, _, err := ClassifyIPv4(bad); err == nil {
			t.Errorf("ClassifyIPv4(%q) succeeded, want error", bad)
		}
	}
	if !ClassRFC1918.BehindCGNAT() || !ClassRFC6598.BehindCGNAT() || ClassPublic.BehindCGNAT() || ClassNone.BehindCGNAT() || ClassOther.BehindCGNAT() {
		t.Fatal("BehindCGNAT mismatch")
	}
}

func TestParsePONStatistics(t *testing.T) {
	p, err := ParsePONStatistics(body(t, CmdPONStats, "pon-statistics.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := PONStats{RxOctets: 681344514, TxOctets: 2521621067, RxPackets: 659285926, TxPackets: 227158766}
	if *p != want {
		t.Fatalf("got %+v, want %+v", *p, want)
	}
	// Counters are 64-bit: values above 2^32 must survive.
	big, err := ParsePONStatistics("Rx octets : 18446744073709551615  \nTx octets : 4294967296  \nRx packets : 1  \nTx packets : 2  \n")
	if err != nil || big.RxOctets != 18446744073709551615 || big.TxOctets != 4294967296 {
		t.Fatalf("64-bit counters: %+v, %v", big, err)
	}
	if _, err := ParsePONStatistics("Rx octets : -1\nTx octets : 1\nRx packets : 1\nTx packets : 1\n"); err == nil {
		t.Fatal("want error for negative counter")
	}
	if _, err := ParsePONStatistics("Tx octets : 1\n"); err == nil {
		t.Fatal("want error for missing Rx octets")
	}
}

func TestCleanOutput(t *testing.T) {
	got, err := cleanOutput(CmdVersion, "\r\ndisplay version\r\n\x1b[1;32mhardware version = X\x1b[0m\r\n\r\nsuccess!\r\nWAP>")
	if err != nil || got != "hardware version = X" {
		t.Fatalf("got %q, %v", got, err)
	}
	_, err = cleanOutput(CmdOptic, "display optic\r\nERROR::Command is not existed\r\n\r\nWAP>")
	var ce *CommandError
	if !errors.As(err, &ce) || ce.Message != "Command is not existed" {
		t.Fatalf("want CommandError, got %v", err)
	}
	_, err = cleanOutput(CmdOptic, "display optic\r\nERROR::Input para is not right\r\nWAP>")
	if !errors.As(err, &ce) || ce.Message != "Input para is not right" {
		t.Fatalf("want CommandError, got %v", err)
	}
}
