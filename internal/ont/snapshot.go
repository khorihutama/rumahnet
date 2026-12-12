// Package ont reads telemetry from a Huawei HG8245W5-6T ONT over local Telnet.
//
// The package is read-only by construction: Session.Run refuses every command
// that is not on the allowlist in commands.go, and the parsers copy only the
// whitelisted fields below. Serial numbers, MAC addresses, IPv6 interface
// identifiers and credentials never reach a Snapshot.
package ont

import "time"

// Snapshot is one poll of the ONT. A nil section means its command failed or
// its output could not be parsed; the reason is listed in Errors.
type Snapshot struct {
	// CollectedAt comes from the collector host clock. The ONT clock is not
	// used: NTP is not running on the device and it reports 1981.
	CollectedAt time.Time     `json:"collected_at"`
	DurationMS  int64         `json:"duration_ms"`
	Version     *Version      `json:"version,omitempty"`
	Device      *Device       `json:"device,omitempty"`
	Optic       *Optic        `json:"optic,omitempty"`
	Temps       *Temperatures `json:"temperatures,omitempty"`
	WAN         *WAN          `json:"wan,omitempty"`
	PON         *PONStats     `json:"pon,omitempty"`
	Errors      []string      `json:"errors,omitempty"`
}

// Complete reports whether every command succeeded and parsed.
func (s *Snapshot) Complete() bool { return len(s.Errors) == 0 }

// Version is the firmware identity from "display version".
type Version struct {
	Hardware        string `json:"hardware"`
	MainSoftware    string `json:"main_software"`
	StandbySoftware string `json:"standby_software,omitempty"`
	Uboot           string `json:"uboot,omitempty"`
}

// Device holds the non-identifying fields of "display deviceInfo".
type Device struct {
	Model         string `json:"model"`
	UptimeSeconds int64  `json:"uptime_seconds"`
}

// Optic is the GPON transceiver state from "display optic". Nil values mean
// the ONT reported "--" (not available), which is different from zero.
type Optic struct {
	LinkStatus   string   `json:"link_status"`
	RxPowerDBm   *float64 `json:"rx_power_dbm"`
	TxPowerDBm   *float64 `json:"tx_power_dbm"`
	BiasMA       *float64 `json:"bias_ma"`
	VoltageMV    *float64 `json:"voltage_mv"`
	TemperatureC *float64 `json:"temperature_c"`
}

// Temperatures is "display board-temperatures".
type Temperatures struct {
	OpticC *float64 `json:"optic_c"`
	SoCC   *float64 `json:"soc_c"`
	// WiFiC has one value per radio as listed by the ONT (2.4 GHz, 5 GHz).
	WiFiC []float64 `json:"wifi_c,omitempty"`
}

// AddressClass tells whether a WAN IPv4 address is reachable from the internet.
type AddressClass string

const (
	ClassNone    AddressClass = "none"    // no IPv4 address on the interface
	ClassRFC1918 AddressClass = "rfc1918" // private range used by the ISP for carrier NAT
	ClassRFC6598 AddressClass = "rfc6598" // 100.64.0.0/10 shared address space (CGNAT)
	ClassPublic  AddressClass = "public"
	ClassOther   AddressClass = "other" // loopback, link-local, multicast and similar
)

// BehindCGNAT reports whether inbound connections from the internet cannot reach this address.
func (c AddressClass) BehindCGNAT() bool { return c == ClassRFC1918 || c == ClassRFC6598 }

// WAN is the internet-facing interface from "display waninfo all detail".
type WAN struct {
	Interface     string       `json:"interface"`
	Status        string       `json:"status"`
	VLAN          string       `json:"vlan,omitempty"`
	IPAcquisition string       `json:"ip_acquisition,omitempty"`
	IPv4          string       `json:"ipv4,omitempty"`
	IPv4Class     AddressClass `json:"ipv4_class"`
	BehindCGNAT   bool         `json:"behind_cgnat"`
	HasIPv6Prefix bool         `json:"has_ipv6_prefix"` // the prefix itself is never kept
	MTU           int          `json:"mtu,omitempty"`
}

// PONStats are the cumulative GPON counters from "display pon statistics".
// They are aggregate PON traffic, not per WAN interface.
type PONStats struct {
	RxOctets       uint64 `json:"rx_octets"`
	TxOctets       uint64 `json:"tx_octets"`
	RxPackets      uint64 `json:"rx_packets"`
	TxPackets      uint64 `json:"tx_packets"`
	DroppedPackets uint64 `json:"dropped_packets"`
}
