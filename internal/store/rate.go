package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Reading is one PON counter reading with the host time it was taken.
type Reading struct {
	At time.Time
	Counters
}

// Throughput is the average speed between two readings, in bits per second.
// It is an average over Window (one poll interval, normally 60 s), not an
// instantaneous speed.
type Throughput struct {
	RxBps  float64
	TxBps  float64
	Window time.Duration
	At     time.Time // time of the newer reading
}

// RateGap says why no throughput could be computed. Empty means it could.
type RateGap string

const (
	GapNone        RateGap = ""
	GapFirst       RateGap = "first_sample"    // only one reading so far
	GapRebooted    RateGap = "rebooted"        // the ONT restarted between the readings
	GapAnomaly     RateGap = "counter_anomaly" // a 64-bit counter went down
	GapClock       RateGap = "clock"           // no time passed, or the host clock went back
	GapTooOld      RateGap = "gap"             // readings too far apart to mean "now"
	GapImplausible RateGap = "implausible"     // faster than the PON link can carry
)

// MaxRateWindow is the longest gap between readings that still gives a
// throughput. Longer gaps (polls failing for a while) report GapTooOld.
const MaxRateWindow = 15 * time.Minute

// maxLinkBps is just above the GPON downstream line rate (2.488 Gbit/s).
// Anything faster is a misread counter, never real traffic.
const maxLinkBps = 2.5e9

// Rate returns the average throughput from prev to cur. It never returns a
// negative value or a spike: a reboot, a 64-bit counter going down, a clock
// step or an impossible speed all report a gap instead. A single 32-bit
// counter wrap is counted correctly.
func Rate(prev, cur Reading) (Throughput, RateGap) {
	window := cur.At.Sub(prev.At)
	switch {
	case window <= 0:
		return Throughput{}, GapClock
	case window > MaxRateWindow:
		return Throughput{}, GapTooOld
	}
	b := baseline{rawRx: prev.RxBytes, rawTx: prev.TxBytes, uptime: prev.UptimeSec, at: prev.At}
	if rebooted(b, cur.Counters, cur.At) {
		return Throughput{}, GapRebooted
	}
	rx, rxStep := counterDelta(prev.RxBytes, cur.RxBytes, false)
	tx, txStep := counterDelta(prev.TxBytes, cur.TxBytes, false)
	if rxStep == StepAnomaly || txStep == StepAnomaly {
		return Throughput{}, GapAnomaly
	}
	sec := window.Seconds()
	t := Throughput{RxBps: float64(rx) * 8 / sec, TxBps: float64(tx) * 8 / sec, Window: window, At: cur.At}
	if t.RxBps > maxLinkBps || t.TxBps > maxLinkBps {
		return Throughput{}, GapImplausible
	}
	return t, GapNone
}

// Summary describes the samples in a time range, for the Telegram /history
// reply. Nil values had no data.
type Summary struct {
	Samples    int64
	Failed     int64 // polls that returned no data
	Partial    int64 // polls with some sections missing
	RxPowerMin *float64
	RxPowerMax *float64
	SoCMin     *float64
	SoCMax     *float64
	OpticMin   *float64
	OpticMax   *float64
	// Speeds over consecutive successful samples. Pairs is how many
	// intervals gave a valid rate; the average weighs each by its length.
	Pairs     int
	RxAvgBps  float64
	TxAvgBps  float64
	RxPeakBps float64
	TxPeakBps float64
}

// Summarize reads the samples in [from, to).
func (s *Store) Summarize(ctx context.Context, from, to time.Time) (Summary, error) {
	var sum Summary
	var rxMin, rxMax, socMin, socMax, opMin, opMax sql.NullFloat64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),
			COALESCE(SUM(ok = 0), 0), COALESCE(SUM(error_kind = 'partial'), 0),
			MIN(rx_power_dbm), MAX(rx_power_dbm), MIN(soc_temp_c), MAX(soc_temp_c),
			MIN(optic_temp_c), MAX(optic_temp_c)
		FROM samples WHERE ts >= ? AND ts < ?`, from.Unix(), to.Unix()).
		Scan(&sum.Samples, &sum.Failed, &sum.Partial, &rxMin, &rxMax, &socMin, &socMax, &opMin, &opMax)
	if err != nil {
		return Summary{}, fmt.Errorf("store: summarize: %w", err)
	}
	sum.RxPowerMin, sum.RxPowerMax = floatPtr(rxMin), floatPtr(rxMax)
	sum.SoCMin, sum.SoCMax = floatPtr(socMin), floatPtr(socMax)
	sum.OpticMin, sum.OpticMax = floatPtr(opMin), floatPtr(opMax)

	rows, err := s.db.QueryContext(ctx, `SELECT ts, pon_rx_bytes, pon_tx_bytes, uptime_sec FROM samples
		WHERE ts >= ? AND ts < ? AND ok = 1 AND pon_rx_bytes IS NOT NULL AND pon_tx_bytes IS NOT NULL
			AND uptime_sec IS NOT NULL
		ORDER BY ts`, from.Unix(), to.Unix())
	if err != nil {
		return Summary{}, fmt.Errorf("store: summarize speed: %w", err)
	}
	defer rows.Close()
	var prev *Reading
	var rxBits, txBits, seconds float64
	for rows.Next() {
		var ts, rx, tx, up int64
		if err := rows.Scan(&ts, &rx, &tx, &up); err != nil {
			return Summary{}, fmt.Errorf("store: summarize speed: %w", err)
		}
		cur := Reading{At: time.Unix(ts, 0), Counters: Counters{RxBytes: uint64(rx), TxBytes: uint64(tx), UptimeSec: up}}
		if prev != nil {
			if t, gap := Rate(*prev, cur); gap == GapNone {
				sec := t.Window.Seconds()
				sum.Pairs++
				rxBits += t.RxBps * sec
				txBits += t.TxBps * sec
				seconds += sec
				sum.RxPeakBps = max(sum.RxPeakBps, t.RxBps)
				sum.TxPeakBps = max(sum.TxPeakBps, t.TxBps)
			}
		}
		prev = &cur
	}
	if err := rows.Err(); err != nil {
		return Summary{}, fmt.Errorf("store: summarize speed: %w", err)
	}
	if seconds > 0 {
		sum.RxAvgBps, sum.TxAvgBps = rxBits/seconds, txBits/seconds
	}
	return sum, nil
}

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	if err := s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("store: ping: %w", err)
	}
	return nil
}
