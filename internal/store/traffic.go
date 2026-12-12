package store

import "time"

// Counters is one reading of the cumulative ONT PON counters together with
// the ONT uptime, which is what tells a reboot apart from a counter wrap.
type Counters struct {
	RxBytes   uint64
	TxBytes   uint64
	UptimeSec int64
}

// Month is the traffic accumulated in one calendar month (host time zone).
// The current month keeps growing; earlier months are archived as they were.
type Month struct {
	Month     string    `json:"month"` // YYYY-MM
	RxBytes   uint64    `json:"rx_bytes"`
	TxBytes   uint64    `json:"tx_bytes"`
	Resets    int64     `json:"resets"`
	Wraps     int64     `json:"wraps"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Step says how a reading was turned into a delta.
type Step string

const (
	StepFirst   Step = "first"    // no earlier reading: baseline only, no delta
	StepNormal  Step = "normal"   // counters went up (or stayed)
	StepReset   Step = "rebooted" // the ONT restarted: the counters started again from zero
	StepWrap    Step = "wrap"     // a 32-bit counter rolled over
	StepAnomaly Step = "anomaly"  // a 64-bit counter went down: count the new value only
)

// TrafficUpdate reports what AddTraffic did with one reading.
type TrafficUpdate struct {
	Month   string
	RxDelta uint64
	TxDelta uint64
	Step    Step
}

const wrap32 = uint64(1) << 32

// rebootSlack absorbs poll jitter when the boot time is derived from
// (host time - uptime). A reboot moves it by at least the old uptime.
const rebootSlack = 10 * time.Minute

type baseline struct {
	month  string
	rawRx  uint64
	rawTx  uint64
	uptime int64
	at     time.Time
}

// rebooted reports whether the ONT restarted between prev and cur.
//
// Uptime going down is a reboot. A counter going down while uptime went up
// is normally a 32-bit wrap, unless the ONT boot time moved forward by more
// than rebootSlack: then the ONT rebooted while the collector was stopped
// for longer than the old uptime, and its counters restarted from zero. The
// boot-time test is only used to explain a counter that went down, so a host
// clock jump alone never turns normal growth into a reset.
func rebooted(prev baseline, cur Counters, at time.Time) bool {
	if cur.UptimeSec < prev.uptime {
		return true
	}
	if cur.RxBytes >= prev.rawRx && cur.TxBytes >= prev.rawTx {
		return false
	}
	prevBoot := prev.at.Add(-time.Duration(prev.uptime) * time.Second)
	curBoot := at.Add(-time.Duration(cur.UptimeSec) * time.Second)
	return curBoot.Sub(prevBoot) > rebootSlack
}

// counterDelta returns the bytes counted since prev. It never goes negative
// and never invents more than one 32-bit wrap.
func counterDelta(prev, cur uint64, reboot bool) (uint64, Step) {
	switch {
	case reboot:
		return cur, StepReset
	case cur >= prev:
		return cur - prev, StepNormal
	case prev < wrap32:
		return wrap32 - prev + cur, StepWrap
	default:
		return cur, StepAnomaly
	}
}
