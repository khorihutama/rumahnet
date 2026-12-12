package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/khorihutama/rumahnet/internal/ont"
)

// ErrorKind classifies a poll outcome without storing the error text, which
// can contain addresses.
type ErrorKind string

const (
	KindNone        ErrorKind = ""            // every command succeeded
	KindPartial     ErrorKind = "partial"     // the poll worked but some sections failed
	KindAuth        ErrorKind = "auth"        // the ONT rejected the login
	KindTimeout     ErrorKind = "timeout"     // the poll ran out of time
	KindUnreachable ErrorKind = "unreachable" // connect or I/O failure
)

// Sample is one row of the samples table. Nil fields were not available.
type Sample struct {
	At          time.Time
	OK          bool
	ErrorKind   ErrorKind
	PollMS      *int64
	RxPowerDBm  *float64
	TxPowerDBm  *float64
	OpticTempC  *float64
	SoCTempC    *float64
	WiFiTempC   *float64 // hottest radio
	UptimeSec   *int64
	LinkOK      *bool
	BehindCGNAT *bool
	IPv4Class   ont.AddressClass // the class only, never the address
	PONRxBytes  *uint64
	PONTxBytes  *uint64
}

// SampleFromPoll keeps the telemetry of a poll. The WAN address, IPv6
// prefix and error text are deliberately dropped.
func SampleFromPoll(at time.Time, snap *ont.Snapshot, pollErr error) Sample {
	x := Sample{At: at}
	switch {
	case errors.Is(pollErr, ont.ErrAuth):
		x.ErrorKind = KindAuth
	case errors.Is(pollErr, context.DeadlineExceeded):
		x.ErrorKind = KindTimeout
	case pollErr != nil || snap == nil:
		x.ErrorKind = KindUnreachable
	}
	if x.ErrorKind != KindNone {
		return x
	}
	x.OK = true
	if !snap.Complete() {
		x.ErrorKind = KindPartial
	}
	ms := snap.DurationMS
	x.PollMS = &ms
	if o := snap.Optic; o != nil {
		x.RxPowerDBm, x.TxPowerDBm = o.RxPowerDBm, o.TxPowerDBm
		ok := strings.EqualFold(o.LinkStatus, "ok")
		x.LinkOK = &ok
		x.OpticTempC = o.TemperatureC
	}
	if t := snap.Temps; t != nil {
		if t.OpticC != nil {
			x.OpticTempC = t.OpticC
		}
		x.SoCTempC = t.SoCC
		if len(t.WiFiC) > 0 {
			hot := slices.Max(t.WiFiC)
			x.WiFiTempC = &hot
		}
	}
	if d := snap.Device; d != nil {
		up := d.UptimeSeconds
		x.UptimeSec = &up
	}
	if w := snap.WAN; w != nil {
		cg := w.BehindCGNAT
		x.BehindCGNAT = &cg
		x.IPv4Class = w.IPv4Class
	}
	if p := snap.PON; p != nil {
		rx, tx := p.RxOctets, p.TxOctets
		x.PONRxBytes, x.PONTxBytes = &rx, &tx
	}
	return x
}

// Counters returns the traffic reading of a sample, or false when the PON
// counters or the uptime are missing. Without uptime a reboot cannot be
// told apart from a wrap, so such a reading is skipped; the next complete
// one still counts everything since the last baseline.
func (x Sample) Counters() (Counters, bool) {
	if !x.OK || x.PONRxBytes == nil || x.PONTxBytes == nil || x.UptimeSec == nil {
		return Counters{}, false
	}
	return Counters{RxBytes: *x.PONRxBytes, TxBytes: *x.PONTxBytes, UptimeSec: *x.UptimeSec}, true
}
